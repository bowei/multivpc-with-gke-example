package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// OrphanGC periodically reconciles GCE Dynamic NICs on cluster Nodes against
// DynamicNICAttachment objects to detect or reap leaked dynamic NICs.
type OrphanGC struct {
	Client            client.Client
	Compute           gcp.ComputeClient
	Interval          time.Duration
	ReapUntrackedNICs bool
}

// Start runs the periodic GC loop until ctx is canceled (implements manager.Runnable).
func (g *OrphanGC) Start(ctx context.Context) error {
	interval := g.Interval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := g.RunOnce(ctx); err != nil {
				log.FromContext(ctx).Error(err, "orphan GC pass failed")
			}
		}
	}
}

// RunOnce executes a single GC pass across all cluster Nodes.
func (g *OrphanGC) RunOnce(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("orphan-gc")

	var nodeList corev1.NodeList
	if err := g.Client.List(ctx, &nodeList); err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	var attList v1alpha1.DynamicNICAttachmentList
	if err := g.Client.List(ctx, &attList); err != nil {
		return fmt.Errorf("list attachments: %w", err)
	}

	tracked := make(map[string]bool, len(attList.Items))
	for i := range attList.Items {
		att := &attList.Items[i]
		p := att.Spec.ParentNIC
		if p == "" {
			p = v1alpha1.DefaultParentNIC
		}
		tracked[fmt.Sprintf("%s|%s.%d", att.Spec.NodeName, p, att.Spec.VLANID)] = true
	}

	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		inst, err := ipam.ParseProviderID(node.Spec.ProviderID)
		if err != nil {
			continue
		}
		nics, err := g.Compute.ListDynamicNICs(ctx, inst.Project, inst.Zone, inst.Name)
		if err != nil {
			logger.Error(err, "failed to list dynamic NICs on node", "node", node.Name)
			continue
		}
		for _, nic := range nics {
			key := fmt.Sprintf("%s|%s", node.Name, nic.Name)
			if tracked[key] {
				continue
			}
			if !g.ReapUntrackedNICs {
				logger.Info("detected untracked GCE dynamic NIC (set --reap-untracked-nics to auto-delete)",
					"node", node.Name, "nic", nic.Name, "subnetwork", nic.Subnetwork)
				continue
			}
			logger.Info("reaping untracked GCE dynamic NIC", "node", node.Name, "nic", nic.Name)
			if err := g.Compute.DeleteDynamicNIC(ctx, inst.Project, inst.Zone, inst.Name, nic.Name); err != nil {
				logger.Error(err, "failed to reap untracked GCE dynamic NIC", "node", node.Name, "nic", nic.Name)
			}
		}
	}
	return nil
}
