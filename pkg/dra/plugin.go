package dra

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/controller"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
	"github.com/bowei/gke-vm-vpc-span/pkg/netns"
)

// MetadataLookup abstracts GCE Metadata Server queries for testability.
type MetadataLookup interface {
	LookupDynamicNIC(ctx context.Context, parentNIC string, vlanID int64) (*gcp.MetadataNIC, *gcp.MetadataVLANInterface, error)
}

// Plugin implements kubeletplugin.DRAPlugin for vpc-span.gke.io.
type Plugin struct {
	NodeName   string
	KubeClient client.Reader
	Store      *Store
	Metadata   MetadataLookup
	OnFatal    func(error)
}

var _ kubeletplugin.DRAPlugin = (*Plugin)(nil)

// PrepareResourceClaims resolves each allocated vpc-span.gke.io device into a PodInterfaceSpec
// and persists it in bbolt for the NRI RunPodSandbox hook.
func (p *Plugin) PrepareResourceClaims(ctx context.Context, claims []*resourcev1.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	results := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, claim := range claims {
		if err := p.prepareOne(ctx, claim); err != nil {
			results[claim.UID] = kubeletplugin.PrepareResult{Err: err}
			continue
		}
		// Network interfaces are plumbed by NRI during RunPodSandbox rather than via CDI.
		results[claim.UID] = kubeletplugin.PrepareResult{}
	}
	return results, nil
}

func (p *Plugin) prepareOne(ctx context.Context, claim *resourcev1.ResourceClaim) error {
	if claim.Status.Allocation == nil {
		return fmt.Errorf("claim %s/%s has no allocation", claim.Namespace, claim.Name)
	}

	var attList v1alpha1.DynamicNICAttachmentList
	if err := p.KubeClient.List(ctx, &attList); err != nil {
		return fmt.Errorf("list DynamicNICAttachments: %w", err)
	}

	var ifaces []netns.PodInterfaceSpec
	for _, res := range claim.Status.Allocation.Devices.Results {
		if res.Driver != v1alpha1.DriverName {
			continue
		}
		parsed, err := ipam.ParseDeviceName(res.Device)
		if err != nil {
			return fmt.Errorf("claim %s/%s device %q: %w", claim.Namespace, claim.Name, res.Device, err)
		}

		cfg, err := controller.ResolveAllocatedConfig(claim, res.Request)
		if err != nil {
			return fmt.Errorf("claim %s/%s request %q config: %w", claim.Namespace, claim.Name, res.Request, err)
		}

		att := findNodeAttachment(attList.Items, p.NodeName, parsed.ParentNIC, parsed.VLANID)
		spec := netns.PodInterfaceSpec{
			HostVLANSpec: netns.HostVLANSpec{
				ParentNIC: parsed.ParentNIC,
				VLANID:    parsed.VLANID,
				MTU:       1460,
			},
			InterfaceName: cfg.InterfaceName,
			IP:            parsed.IP,
			PrefixLen:     32,
			IPVLanMode:    cfg.IPVLanMode,
			Routes:        cfg.Routes,
		}
		if att != nil {
			spec.VLANMAC = att.Status.MACAddress
			spec.GatewayIP = att.Status.GatewayIP
			if att.Status.MTU > 0 {
				spec.MTU = att.Status.MTU
			}
		}

		// Enrich with GCE Metadata Server (parent MAC, VLAN MAC, gateway, subnetmask, MTU).
		if p.Metadata != nil {
			parentMeta, vlanMeta, err := p.Metadata.LookupDynamicNIC(ctx, parsed.ParentNIC, parsed.VLANID)
			if err != nil {
				klog.Warningf("metadata lookup failed for %s.%d (continuing with CR status): %v", parsed.ParentNIC, parsed.VLANID, err)
			} else {
				if parentMeta != nil && parentMeta.MAC != "" {
					spec.ParentMAC = parentMeta.MAC
				}
				if vlanMeta != nil {
					if vlanMeta.MAC != "" {
						spec.VLANMAC = vlanMeta.MAC
					}
					if vlanMeta.Gateway != "" {
						spec.GatewayIP = vlanMeta.Gateway
					}
					if vlanMeta.MTU > 0 {
						spec.MTU = vlanMeta.MTU
					}
					if maskBits := subnetMaskToPrefixLen(vlanMeta.Subnetmask); maskBits > 0 && spec.IPVLanMode == "l2" {
						spec.PrefixLen = maskBits
					}
				}
			}
		}

		ifaces = append(ifaces, spec)
	}

	if len(ifaces) == 0 {
		return nil
	}

	podUIDs := extractPodUIDs(claim)
	return p.Store.Put(PreparedClaim{
		ClaimUID:       string(claim.UID),
		ClaimNamespace: claim.Namespace,
		ClaimName:      claim.Name,
		PodUIDs:        podUIDs,
		Interfaces:     ifaces,
	})
}

// UnprepareResourceClaims removes persisted claim state from bbolt idempotently.
func (p *Plugin) UnprepareResourceClaims(_ context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	results := make(map[types.UID]error, len(claims))
	for _, claim := range claims {
		results[claim.UID] = p.Store.Delete(string(claim.UID))
	}
	return results, nil
}

// HandleError logs background ResourceSlice/DRA errors and invokes OnFatal for unrecoverable failures.
func (p *Plugin) HandleError(_ context.Context, err error, msg string) {
	klog.Errorf("DRA plugin error (%s): %v", msg, err)
	if !errors.Is(err, kubeletplugin.ErrRecoverable) && p.OnFatal != nil {
		p.OnFatal(err)
	}
}

func findNodeAttachment(items []v1alpha1.DynamicNICAttachment, nodeName, parentNIC string, vlanID int64) *v1alpha1.DynamicNICAttachment {
	for i := range items {
		a := &items[i]
		p := a.Spec.ParentNIC
		if p == "" {
			p = v1alpha1.DefaultParentNIC
		}
		if a.Spec.NodeName == nodeName && p == parentNIC && a.Spec.VLANID == vlanID {
			return a
		}
	}
	return nil
}

func extractPodUIDs(claim *resourcev1.ResourceClaim) []string {
	var uids []string
	for _, ref := range claim.Status.ReservedFor {
		if ref.Resource == "pods" && ref.UID != "" && !slices.Contains(uids, string(ref.UID)) {
			uids = append(uids, string(ref.UID))
		}
	}
	for _, ref := range claim.OwnerReferences {
		if ref.Kind == "Pod" && ref.UID != "" && !slices.Contains(uids, string(ref.UID)) {
			uids = append(uids, string(ref.UID))
		}
	}
	return uids
}

func subnetMaskToPrefixLen(maskStr string) int {
	ip := net.ParseIP(maskStr)
	if ip == nil {
		return 0
	}
	v4 := ip.To4()
	if v4 == nil {
		return 0
	}
	ones, _ := net.IPv4Mask(v4[0], v4[1], v4[2], v4[3]).Size()
	return ones
}
