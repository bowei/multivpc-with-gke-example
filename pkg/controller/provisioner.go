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

// ProvisionerReconciler watches unallocated ResourceClaims for driver vpc-span.gke.io
// and creates DynamicNICAttachment objects when additional Node capacity is needed.
type ProvisionerReconciler struct {
	client.Client
	// APIReader bypasses the informer cache when listing DynamicNICAttachments so back-to-back
	// reconciles immediately observe newly created attachments and never allocate duplicate VLAN IDs.
	APIReader             client.Reader
	Compute               gcp.ComputeClient
	MaxDynamicNICsPerNode int
	RequeueDelay          time.Duration

	// Dataplane V2 parent NIC selection controls.
	DataplaneV2Mode    string // auto | secondary-nic | tcx-bypass | disabled
	SecondaryParentNIC string // default: nic1
	TCXFallback        bool   // when true in auto mode, falls back to nic0 if no node has SecondaryParentNIC

	mu sync.Mutex
}

// Reconcile evaluates one ResourceClaim for JIT Dynamic NIC provisioning.
func (r *ProvisionerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var claim resourcev1.ResourceClaim
	if err := r.Get(ctx, req.NamespacedName, &claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Only act on unallocated, live claims.
	if claim.DeletionTimestamp != nil || claim.Status.Allocation != nil {
		return ctrl.Result{}, nil
	}

	classes, err := r.listDeviceClasses(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	reqConfigs, err := ResolveClaimConfigs(&claim, classes)
	if err != nil {
		logger.Error(err, "failed to resolve VPCAttachmentConfig for claim")
		return ctrl.Result{}, nil
	}
	if len(reqConfigs) == 0 {
		return ctrl.Result{}, nil
	}

	// Serialize Node + VLAN selection and attachment creation using uncached attachment reads.
	r.mu.Lock()
	defer r.mu.Unlock()

	var nodeList corev1.NodeList
	if err := r.List(ctx, &nodeList); err != nil {
		return ctrl.Result{}, err
	}

	attReader := r.APIReader
	if attReader == nil {
		attReader = r.Client
	}
	var attList v1alpha1.DynamicNICAttachmentList
	if err := attReader.List(ctx, &attList); err != nil {
		return ctrl.Result{}, err
	}

	pod := r.findOwningPod(ctx, &claim)

	// Gather all vpc-span subnetworks required by this Pod across all of its ResourceClaims
	// so multi-VPC Pods (e.g. Pod C attached to vpc-extra-1 and vpc-extra-2) co-locate onto one Node.
	allConfigs := reqConfigs
	if pod != nil {
		podConfigs, err := r.resolveAllPodConfigs(ctx, pod, classes)
		if err == nil && len(podConfigs) > 0 {
			allConfigs = podConfigs
		}
	}

	cfgBySubnet := make(map[string]ClaimRequestConfig, len(allConfigs))
	var requiredSubnets []string
	explicitParentNIC := ""
	for _, rc := range allConfigs {
		if _, seen := cfgBySubnet[rc.SubnetworkRef.Canonical]; !seen {
			cfgBySubnet[rc.SubnetworkRef.Canonical] = rc
			requiredSubnets = append(requiredSubnets, rc.SubnetworkRef.Canonical)
			if rc.Config.ParentNIC != "" {
				explicitParentNIC = rc.Config.ParentNIC
			}
		}
	}

	if HasColocatedCapacity(nodeList.Items, attList.Items, pod, requiredSubnets) {
		logger.V(1).Info("existing node has capacity (or attachments in progress) for all required subnetworks",
			"subnetworks", requiredSubnets, "claim", req.NamespacedName)
		return ctrl.Result{}, nil
	}

	dpReader := r.APIReader
	if dpReader == nil {
		dpReader = r.Client
	}
	nicDecision, err := ResolveParentNIC(
		ctx,
		dpReader,
		r.Compute,
		nodeList.Items,
		explicitParentNIC,
		r.DataplaneV2Mode,
		r.SecondaryParentNIC,
		r.TCXFallback,
	)
	if err != nil {
		logger.Info("unable to resolve parent NIC for Dataplane V2 policy; will retry",
			"subnetworks", requiredSubnets, "reason", err.Error())
		delay := r.RequeueDelay
		if delay == 0 {
			delay = 10 * time.Second
		}
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	if nicDecision.UsedDPv2 {
		logger.Info("Dataplane V2 parent NIC policy applied",
			"parentNIC", nicDecision.ParentNIC,
			"tcxFallback", nicDecision.UsedTCXFallback,
			"eligibleNodes", len(nicDecision.CandidateNodes))
	}

	plan, err := SelectColocationCandidate(
		nicDecision.CandidateNodes,
		attList.Items,
		pod,
		requiredSubnets,
		nicDecision.ParentNIC,
		r.MaxDynamicNICsPerNode,
	)
	if err != nil {
		logger.Info("no candidate node currently available; will retry",
			"subnetworks", requiredSubnets, "parentNIC", nicDecision.ParentNIC, "reason", err.Error())
		delay := r.RequeueDelay
		if delay == 0 {
			delay = 10 * time.Second
		}
		return ctrl.Result{RequeueAfter: delay}, nil
	}

	for _, missing := range plan.Missing {
		rc := cfgBySubnet[missing.Subnetwork]
		attName := ipam.AttachmentName(plan.Node.Name, rc.SubnetworkRef.Canonical)
		idleSec := int32(v1alpha1.DefaultIdleTimeoutSeconds)
		if rc.Config.IdleTimeoutSeconds != nil {
			idleSec = *rc.Config.IdleTimeoutSeconds
		}

		parentNIC := rc.Config.ParentNIC
		if parentNIC == "" {
			parentNIC = nicDecision.ParentNIC
		}

		att := &v1alpha1.DynamicNICAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name: attName,
				Labels: map[string]string{
					"vpc-span.gke.io/node": plan.Node.Name,
				},
			},
			Spec: v1alpha1.DynamicNICAttachmentSpec{
				NodeName:            plan.Node.Name,
				Project:             plan.Instance.Project,
				Zone:                plan.Instance.Zone,
				InstanceName:        plan.Instance.Name,
				ParentNIC:           parentNIC,
				VLANID:              missing.VLANID,
				Subnetwork:          rc.SubnetworkRef.Canonical,
				AliasPrefixLength:   rc.Config.AliasPrefixLength,
				SubnetworkRangeName: rc.Config.SubnetworkRangeName,
				IdleTimeoutSeconds:  idleSec,
			},
		}
		controllerutil.AddFinalizer(att, v1alpha1.FinalizerName)

		if err := r.Create(ctx, att); err != nil {
			if apierrors.IsAlreadyExists(err) {
				logger.V(1).Info("DynamicNICAttachment already exists", "attachment", attName)
				continue
			}
			return ctrl.Result{}, fmt.Errorf("create DynamicNICAttachment %s: %w", attName, err)
		}

		logger.Info("created DynamicNICAttachment for pending ResourceClaim",
			"attachment", attName, "node", plan.Node.Name, "vlan", missing.VLANID,
			"subnetwork", rc.SubnetworkRef.Canonical)
	}

	return ctrl.Result{}, nil
}

func (r *ProvisionerReconciler) resolveAllPodConfigs(
	ctx context.Context,
	pod *corev1.Pod,
	classes map[string]*resourcev1.DeviceClass,
) ([]ClaimRequestConfig, error) {
	var claimList resourcev1.ResourceClaimList
	if err := r.List(ctx, &claimList, client.InNamespace(pod.Namespace)); err != nil {
		return nil, err
	}

	directNames := make(map[string]bool)
	for _, rc := range pod.Spec.ResourceClaims {
		if rc.ResourceClaimName != nil && *rc.ResourceClaimName != "" {
			directNames[*rc.ResourceClaimName] = true
		}
	}
	for _, st := range pod.Status.ResourceClaimStatuses {
		if st.ResourceClaimName != nil && *st.ResourceClaimName != "" {
			directNames[*st.ResourceClaimName] = true
		}
	}

	var all []ClaimRequestConfig
	for i := range claimList.Items {
		c := &claimList.Items[i]
		if c.DeletionTimestamp != nil {
			continue
		}
		ownedByPod := directNames[c.Name]
		if !ownedByPod {
			for _, ref := range c.OwnerReferences {
				if ref.Kind == "Pod" && (ref.UID == pod.UID || ref.Name == pod.Name) {
					ownedByPod = true
					break
				}
			}
		}
		if !ownedByPod {
			continue
		}
		cfgs, err := ResolveClaimConfigs(c, classes)
		if err != nil {
			continue
		}
		all = append(all, cfgs...)
	}
	return all, nil
}

func (r *ProvisionerReconciler) listDeviceClasses(ctx context.Context) (map[string]*resourcev1.DeviceClass, error) {
	var dcList resourcev1.DeviceClassList
	if err := r.List(ctx, &dcList); err != nil {
		return nil, err
	}
	out := make(map[string]*resourcev1.DeviceClass, len(dcList.Items))
	for i := range dcList.Items {
		out[dcList.Items[i].Name] = &dcList.Items[i]
	}
	return out, nil
}

func (r *ProvisionerReconciler) findOwningPod(ctx context.Context, claim *resourcev1.ResourceClaim) *corev1.Pod {
	for _, ref := range claim.OwnerReferences {
		if ref.Kind == "Pod" {
			var pod corev1.Pod
			if err := r.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ref.Name}, &pod); err == nil {
				return &pod
			}
		}
	}
	return nil
}

// SetupWithManager registers ProvisionerReconciler with controller-runtime Manager.
func (r *ProvisionerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&resourcev1.ResourceClaim{}).
		Named("vpc-span-provisioner").
		Complete(r)
}
