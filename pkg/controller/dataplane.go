package controller

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

const (
	// DPv2ModeAuto detects GKE Dataplane V2 (anetd/Cilium) and uses the secondary parent NIC
	// (e.g. nic1) when available, with optional fallback to nic0 + TCX VLAN bypass.
	DPv2ModeAuto = "auto"

	// DPv2ModeSecondaryNIC always requires attaching Dynamic NICs to the secondary parent NIC.
	DPv2ModeSecondaryNIC = "secondary-nic"

	// DPv2ModeTCXBypass always attaches Dynamic NICs to nic0 (relying on node-agent TCX VLAN bypass).
	DPv2ModeTCXBypass = "tcx-bypass"

	// DPv2ModeDisabled disables Dataplane V2 detection and uses nic0.
	DPv2ModeDisabled = "disabled"

	// DefaultSecondaryParentNIC is the default secondary vNIC created by GKE --additional-node-network.
	DefaultSecondaryParentNIC = "nic1"
)

// DetectDataplaneV2 returns true if the cluster is running GKE Dataplane V2 (anetd / Cilium),
// detected via the kube-system/anetd DaemonSet or kube-system/cilium-config ConfigMap.
func DetectDataplaneV2(ctx context.Context, reader client.Reader) (bool, error) {
	if reader == nil {
		return false, nil
	}

	var ds appsv1.DaemonSet
	err := reader.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "anetd"}, &ds)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("check kube-system/anetd daemonset: %w", err)
	}

	var cm corev1.ConfigMap
	err = reader.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "cilium-config"}, &cm)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("check kube-system/cilium-config configmap: %w", err)
	}

	return false, nil
}

// ParentNICDecision holds the resolved parent NIC and the filtered set of candidate Nodes that support it.
type ParentNICDecision struct {
	ParentNIC      string
	CandidateNodes []corev1.Node
	UsedDPv2       bool
	UsedTCXFallback bool
}

// ResolveParentNIC determines which parent vNIC (nic0 vs secondary e.g. nic1) should anchor
// Dynamic NICs and filters candidate nodes accordingly.
func ResolveParentNIC(
	ctx context.Context,
	reader client.Reader,
	compute gcp.ComputeClient,
	nodes []corev1.Node,
	explicitParentNIC string,
	mode string,
	secondaryParentNIC string,
	tcxFallback bool,
) (ParentNICDecision, error) {
	if secondaryParentNIC == "" {
		secondaryParentNIC = DefaultSecondaryParentNIC
	}
	if mode == "" {
		mode = DPv2ModeAuto
	}

	// Explicit parentNIC in VPCAttachmentConfig always wins.
	if explicitParentNIC != "" {
		filtered := filterNodesWithParentNIC(ctx, compute, nodes, explicitParentNIC)
		if len(filtered) == 0 && explicitParentNIC != v1alpha1.DefaultParentNIC {
			return ParentNICDecision{}, fmt.Errorf("no node has explicitly requested parentNIC %q", explicitParentNIC)
		}
		if len(filtered) == 0 {
			filtered = nodes
		}
		return ParentNICDecision{
			ParentNIC:      explicitParentNIC,
			CandidateNodes: filtered,
		}, nil
	}

	switch mode {
	case DPv2ModeDisabled, DPv2ModeTCXBypass:
		return ParentNICDecision{
			ParentNIC:       v1alpha1.DefaultParentNIC,
			CandidateNodes:  nodes,
			UsedDPv2:        mode == DPv2ModeTCXBypass,
			UsedTCXFallback: mode == DPv2ModeTCXBypass,
		}, nil

	case DPv2ModeSecondaryNIC:
		filtered := filterNodesWithParentNIC(ctx, compute, nodes, secondaryParentNIC)
		if len(filtered) == 0 {
			return ParentNICDecision{}, fmt.Errorf("dataplane-v2-mode=secondary-nic: no node has parent NIC %q (add a node pool with --additional-node-network)", secondaryParentNIC)
		}
		return ParentNICDecision{
			ParentNIC:      secondaryParentNIC,
			CandidateNodes: filtered,
			UsedDPv2:       true,
		}, nil

	case DPv2ModeAuto:
		isDPv2, err := DetectDataplaneV2(ctx, reader)
		if err != nil {
			return ParentNICDecision{}, err
		}
		if !isDPv2 {
			return ParentNICDecision{
				ParentNIC:      v1alpha1.DefaultParentNIC,
				CandidateNodes: nodes,
			}, nil
		}

		// Dataplane V2 detected: prefer nodes with secondaryParentNIC (Option 2).
		filtered := filterNodesWithParentNIC(ctx, compute, nodes, secondaryParentNIC)
		if len(filtered) > 0 {
			return ParentNICDecision{
				ParentNIC:      secondaryParentNIC,
				CandidateNodes: filtered,
				UsedDPv2:       true,
			}, nil
		}

		// No node has secondaryParentNIC: optionally fall back to nic0 + TCX bypass (Option 1).
		if tcxFallback {
			return ParentNICDecision{
				ParentNIC:       v1alpha1.DefaultParentNIC,
				CandidateNodes:  nodes,
				UsedDPv2:        true,
				UsedTCXFallback: true,
			}, nil
		}

		return ParentNICDecision{}, fmt.Errorf(
			"GKE Dataplane V2 detected, but no node has secondary parent NIC %q "+
				"(create a node pool with --additional-node-network or enable --tcx-fallback with --tcx-vlan-bypass on node-agent)",
			secondaryParentNIC,
		)

	default:
		return ParentNICDecision{}, fmt.Errorf("invalid dataplane-v2-mode %q (expected auto|secondary-nic|tcx-bypass|disabled)", mode)
	}
}

func filterNodesWithParentNIC(ctx context.Context, compute gcp.ComputeClient, nodes []corev1.Node, targetNIC string) []corev1.Node {
	if compute == nil {
		if targetNIC == v1alpha1.DefaultParentNIC {
			return nodes
		}
		return nil
	}
	var matched []corev1.Node
	for _, node := range nodes {
		inst, err := ipam.ParseProviderID(node.Spec.ProviderID)
		if err != nil {
			continue
		}
		nics, err := compute.ListParentNICs(ctx, inst.Project, inst.Zone, inst.Name)
		if err != nil {
			continue
		}
		if slices.Contains(nics, targetNIC) {
			matched = append(matched, node)
		}
	}
	return matched
}
