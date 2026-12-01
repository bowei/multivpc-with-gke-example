package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// AttachmentReconciler drives the GCE Dynamic NIC attach / 2-phase safe drain / detach lifecycle
// for DynamicNICAttachment resources.
type AttachmentReconciler struct {
	client.Client
	Compute             gcp.ComputeClient
	Now                 func() time.Time
	PollInterval        time.Duration
	DefaultIdleTimeout  time.Duration
	nodeLocksMu         sync.Mutex
	nodeLocks           map[string]*sync.Mutex
}

func (r *AttachmentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *AttachmentReconciler) pollInterval() time.Duration {
	if r.PollInterval > 0 {
		return r.PollInterval
	}
	return 15 * time.Second
}

func (r *AttachmentReconciler) lockNode(nodeName string) func() {
	r.nodeLocksMu.Lock()
	if r.nodeLocks == nil {
		r.nodeLocks = make(map[string]*sync.Mutex)
	}
	mu := r.nodeLocks[nodeName]
	if mu == nil {
		mu = &sync.Mutex{}
		r.nodeLocks[nodeName] = mu
	}
	r.nodeLocksMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

// Reconcile drives one DynamicNICAttachment through its state machine.
func (r *AttachmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var att v1alpha1.DynamicNICAttachment
	if err := r.Get(ctx, req.NamespacedName, &att); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion requested externally or after Detaching completes.
	if att.DeletionTimestamp != nil {
		return r.handleDetach(ctx, &att)
	}

	// Ensure finalizer is installed before calling GCE.
	if !controllerutil.ContainsFinalizer(&att, v1alpha1.FinalizerName) {
		controllerutil.AddFinalizer(&att, v1alpha1.FinalizerName)
		if err := r.Update(ctx, &att); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	// Check if the underlying Node still exists. If the Node is gone, clean up immediately.
	var node corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: att.Spec.NodeName}, &node); apierrors.IsNotFound(err) {
		logger.Info("node no longer exists; detaching orphaned attachment",
			"attachment", att.Name, "node", att.Spec.NodeName)
		return r.handleDetach(ctx, &att)
	} else if err != nil {
		return ctrl.Result{}, err
	}

	switch att.Status.Phase {
	case "", v1alpha1.PhasePending, v1alpha1.PhaseAttaching:
		return r.handleAttach(ctx, &att)
	case v1alpha1.PhaseReady:
		return r.handleReady(ctx, &att)
	case v1alpha1.PhaseDraining:
		return r.handleDraining(ctx, &att)
	case v1alpha1.PhaseDetaching:
		return r.handleDetach(ctx, &att)
	case v1alpha1.PhaseFailed:
		// Retry attach on next poll if still needed, or clean up if idle.
		return r.handleAttach(ctx, &att)
	default:
		return ctrl.Result{}, nil
	}
}

func (r *AttachmentReconciler) handleAttach(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if att.Status.Phase != v1alpha1.PhaseAttaching {
		att.Status.Phase = v1alpha1.PhaseAttaching
		att.Status.Message = "attaching GCE dynamic NIC"
		if err := r.Status().Update(ctx, att); err != nil {
			return ctrl.Result{}, err
		}
	}

	unlock := r.lockNode(att.Spec.NodeName)
	defer unlock()

	prefixLen := att.Spec.AliasPrefixLength
	if prefixLen == 0 {
		prefixLen = v1alpha1.DefaultAliasPrefixLength
	}
	parentNIC := att.Spec.ParentNIC
	if parentNIC == "" {
		parentNIC = v1alpha1.DefaultParentNIC
	}

	info, err := r.Compute.AddDynamicNIC(ctx, gcp.AddDynamicNICRequest{
		Project:             att.Spec.Project,
		Zone:                att.Spec.Zone,
		InstanceName:        att.Spec.InstanceName,
		ParentNIC:           parentNIC,
		VLANID:              att.Spec.VLANID,
		Subnetwork:          att.Spec.Subnetwork,
		AliasPrefixLength:   prefixLen,
		SubnetworkRangeName: att.Spec.SubnetworkRangeName,
	})
	if err != nil {
		logger.Error(err, "failed to attach GCE dynamic NIC", "attachment", att.Name)
		att.Status.Phase = v1alpha1.PhaseFailed
		att.Status.Message = err.Error()
		_ = r.Status().Update(ctx, att)
		return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
	}

	ips, err := ipam.ExpandCIDRs(info.AliasCIDRs)
	if err != nil {
		att.Status.Phase = v1alpha1.PhaseFailed
		att.Status.Message = fmt.Sprintf("expand alias CIDRs: %v", err)
		_ = r.Status().Update(ctx, att)
		return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
	}

	now := metav1.NewTime(r.now())
	att.Status.Phase = v1alpha1.PhaseReady
	att.Status.NetworkInterfaceName = info.Name
	att.Status.Network = info.Network
	att.Status.PrimaryIP = info.PrimaryIP
	att.Status.GatewayIP = info.GatewayIP
	att.Status.MTU = info.MTU
	att.Status.AliasCIDRs = info.AliasCIDRs
	att.Status.TotalIPs = int32(len(ips))
	att.Status.LastUsedTime = &now
	att.Status.Message = fmt.Sprintf("ready with %d alias IPs", len(ips))

	if err := r.Status().Update(ctx, att); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("GCE dynamic NIC attached and ready",
		"attachment", att.Name, "nic", info.Name, "aliasCIDRs", info.AliasCIDRs, "totalIPs", len(ips))
	return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
}

func (r *AttachmentReconciler) handleReady(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	allocated, err := r.countAllocatedClaims(ctx, att)
	if err != nil {
		return ctrl.Result{}, err
	}

	now := r.now()
	changed := att.Status.AllocatedClaims != int32(allocated)
	att.Status.AllocatedClaims = int32(allocated)

	if allocated > 0 {
		t := metav1.NewTime(now)
		att.Status.LastUsedTime = &t
		changed = true
	} else if att.Status.LastUsedTime == nil {
		t := metav1.NewTime(now)
		att.Status.LastUsedTime = &t
		changed = true
	}

	if allocated == 0 {
		idleTimeout := r.idleTimeoutFor(att)
		idleFor := now.Sub(att.Status.LastUsedTime.Time)
		if idleFor >= idleTimeout {
			// Double-check whether any unallocated ResourceClaim still needs this subnetwork.
			pending, err := r.hasPendingClaimForSubnetwork(ctx, att.Spec.Subnetwork)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !pending {
				logger.Info("attachment idle timeout reached; entering Draining phase",
					"attachment", att.Name, "idleFor", idleFor)
				att.Status.Phase = v1alpha1.PhaseDraining
				att.Status.Message = "draining ResourceSlice before GCE detach"
				if err := r.Status().Update(ctx, att); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
		}
	}

	if changed {
		if err := r.Status().Update(ctx, att); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
}

func (r *AttachmentReconciler) handleDraining(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Step 1: Check if a Claim raced in and was allocated before ResourceSlice removal took effect.
	allocated, err := r.countAllocatedClaims(ctx, att)
	if err != nil {
		return ctrl.Result{}, err
	}
	if allocated > 0 {
		logger.Info("claim allocated during drain; aborting drain and returning to Ready",
			"attachment", att.Name, "allocatedClaims", allocated)
		now := metav1.NewTime(r.now())
		att.Status.Phase = v1alpha1.PhaseReady
		att.Status.AllocatedClaims = int32(allocated)
		att.Status.LastUsedTime = &now
		att.Status.Message = "drain aborted due to new claim allocation"
		if err := r.Status().Update(ctx, att); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
	}

	// Step 2: Confirm the Node Agent has removed this attachment's devices from ResourceSlices.
	published, err := r.isPublishedInResourceSlices(ctx, att)
	if err != nil {
		return ctrl.Result{}, err
	}
	if published {
		logger.V(1).Info("waiting for Node Agent to withdraw devices from ResourceSlice", "attachment", att.Name)
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	// Step 3: Safe to transition to Detaching.
	att.Status.Phase = v1alpha1.PhaseDetaching
	att.Status.Message = "detaching GCE dynamic NIC"
	if err := r.Status().Update(ctx, att); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

func (r *AttachmentReconciler) handleDetach(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	nicName := att.Status.NetworkInterfaceName
	if nicName == "" && att.Spec.ParentNIC != "" && att.Spec.VLANID > 0 {
		nicName = fmt.Sprintf("%s.%d", att.Spec.ParentNIC, att.Spec.VLANID)
	}

	if nicName != "" {
		unlock := r.lockNode(att.Spec.NodeName)
		err := r.Compute.DeleteDynamicNIC(ctx, att.Spec.Project, att.Spec.Zone, att.Spec.InstanceName, nicName)
		unlock()
		if err != nil {
			logger.Error(err, "failed to delete GCE dynamic NIC", "attachment", att.Name, "nic", nicName)
			return ctrl.Result{RequeueAfter: r.pollInterval()}, nil
		}
		logger.Info("deleted GCE dynamic NIC", "attachment", att.Name, "nic", nicName)
	}

	if controllerutil.ContainsFinalizer(att, v1alpha1.FinalizerName) {
		controllerutil.RemoveFinalizer(att, v1alpha1.FinalizerName)
		if err := r.Update(ctx, att); err != nil {
			return ctrl.Result{}, err
		}
	}

	if att.DeletionTimestamp == nil {
		if err := r.Delete(ctx, att); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *AttachmentReconciler) idleTimeoutFor(att *v1alpha1.DynamicNICAttachment) time.Duration {
	if att.Spec.IdleTimeoutSeconds > 0 {
		return time.Duration(att.Spec.IdleTimeoutSeconds) * time.Second
	}
	if r.DefaultIdleTimeout > 0 {
		return r.DefaultIdleTimeout
	}
	return time.Duration(v1alpha1.DefaultIdleTimeoutSeconds) * time.Second
}

func (r *AttachmentReconciler) countAllocatedClaims(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (int, error) {
	var claimList resourcev1.ResourceClaimList
	if err := r.List(ctx, &claimList); err != nil {
		return 0, err
	}
	count := 0
	for i := range claimList.Items {
		claim := &claimList.Items[i]
		if claim.Status.Allocation == nil {
			continue
		}
		for _, res := range claim.Status.Allocation.Devices.Results {
			if res.Driver != v1alpha1.DriverName || res.Pool != att.Spec.NodeName {
				continue
			}
			parsed, err := ipam.ParseDeviceName(res.Device)
			if err != nil {
				continue
			}
			if parsed.ParentNIC == att.Spec.ParentNIC && parsed.VLANID == att.Spec.VLANID {
				count++
			}
		}
	}
	return count, nil
}

func (r *AttachmentReconciler) hasPendingClaimForSubnetwork(ctx context.Context, canonicalSubnetwork string) (bool, error) {
	var claimList resourcev1.ResourceClaimList
	if err := r.List(ctx, &claimList); err != nil {
		return false, err
	}
	var dcList resourcev1.DeviceClassList
	if err := r.List(ctx, &dcList); err != nil {
		return false, err
	}
	classes := make(map[string]*resourcev1.DeviceClass, len(dcList.Items))
	for i := range dcList.Items {
		classes[dcList.Items[i].Name] = &dcList.Items[i]
	}

	for i := range claimList.Items {
		claim := &claimList.Items[i]
		if claim.DeletionTimestamp != nil || claim.Status.Allocation != nil {
			continue
		}
		cfgs, err := ResolveClaimConfigs(claim, classes)
		if err != nil {
			continue
		}
		for _, cfg := range cfgs {
			if cfg.SubnetworkRef.Canonical == canonicalSubnetwork {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *AttachmentReconciler) isPublishedInResourceSlices(ctx context.Context, att *v1alpha1.DynamicNICAttachment) (bool, error) {
	var sliceList resourcev1.ResourceSliceList
	if err := r.List(ctx, &sliceList); err != nil {
		return false, err
	}
	for i := range sliceList.Items {
		sl := &sliceList.Items[i]
		if sl.Spec.Driver != v1alpha1.DriverName {
			continue
		}
		if sl.Spec.NodeName == nil || *sl.Spec.NodeName != att.Spec.NodeName {
			continue
		}
		for _, dev := range sl.Spec.Devices {
			if a, ok := dev.Attributes[v1alpha1.AttrAttachment]; ok && a.StringValue != nil && *a.StringValue == att.Name {
				return true, nil
			}
			if parsed, err := ipam.ParseDeviceName(dev.Name); err == nil {
				if parsed.ParentNIC == att.Spec.ParentNIC && parsed.VLANID == att.Spec.VLANID {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// SetupWithManager registers AttachmentReconciler with controller-runtime Manager.
func (r *AttachmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.DynamicNICAttachment{}).
		Named("vpc-span-attachment").
		Complete(r)
}
