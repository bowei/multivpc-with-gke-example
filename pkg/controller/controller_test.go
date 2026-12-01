package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := resourcev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func makeNode(name, zone string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.NodeSpec{
			ProviderID: "gce://cluster-proj/" + zone + "/" + name,
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
		},
	}
}

func makeDeviceClass(t *testing.T, name, subnetwork string, prefixLen int32) *resourcev1.DeviceClass {
	t.Helper()
	idle := int32(60)
	raw, err := json.Marshal(&v1alpha1.VPCAttachmentConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: v1alpha1.GroupVersion.String(),
			Kind:       "VPCAttachmentConfig",
		},
		Subnetwork:         subnetwork,
		AliasPrefixLength:  prefixLen,
		InterfaceName:      "net1",
		IPVLanMode:         "l2",
		IdleTimeoutSeconds: &idle,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: resourcev1.DeviceClassSpec{
			Config: []resourcev1.DeviceClassConfiguration{
				{
					DeviceConfiguration: resourcev1.DeviceConfiguration{
						Opaque: &resourcev1.OpaqueDeviceConfiguration{
							Driver:     v1alpha1.DriverName,
							Parameters: runtime.RawExtension{Raw: raw},
						},
					},
				},
			},
		},
	}
}

func makePendingClaim(ns, name, dcName string) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			UID:       types.UID("uid-" + name),
		},
		Spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{
				Requests: []resourcev1.DeviceRequest{
					{
						Name: "nic",
						Exactly: &resourcev1.ExactDeviceRequest{
							DeviceClassName: dcName,
						},
					},
				},
			},
		},
	}
}

func TestProvisionerMultiPodReuseAndScaleOut(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)
	subnet := "projects/proj-b/regions/us-central1/subnetworks/subnet-1"

	node1 := makeNode("node-1", "us-central1-a")
	node2 := makeNode("node-2", "us-central1-a")
	dc := makeDeviceClass(t, "vpc-b-subnet-1", subnet, 29) // /29 = 8 IPs
	claim1 := makePendingClaim("default", "claim-1", "vpc-b-subnet-1")
	claim2 := makePendingClaim("default", "claim-2", "vpc-b-subnet-1")

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.DynamicNICAttachment{}).
		WithObjects(node1, node2, dc, claim1, claim2).
		Build()

	fakeGCE := gcp.NewFakeComputeClient()
	prov := &ProvisionerReconciler{Client: cl, MaxDynamicNICsPerNode: 10}
	attRec := &AttachmentReconciler{Client: cl, Compute: fakeGCE}

	// 1. Cold attach for claim-1 -> creates 1 DynamicNICAttachment on node-1.
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-1"}}); err != nil {
		t.Fatalf("provisioner claim-1 failed: %v", err)
	}
	var attList v1alpha1.DynamicNICAttachmentList
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(attList.Items))
	}
	attName := attList.Items[0].Name
	if attList.Items[0].Spec.NodeName != "node-1" || attList.Items[0].Spec.VLANID != 2 {
		t.Fatalf("unexpected attachment spec: %+v", attList.Items[0].Spec)
	}

	// Drive AttachmentReconciler -> calls GCE AddDynamicNIC -> Ready with 8 IPs.
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatalf("attachment reconcile failed: %v", err)
	}
	var att v1alpha1.DynamicNICAttachment
	if err := cl.Get(ctx, types.NamespacedName{Name: attName}, &att); err != nil {
		t.Fatal(err)
	}
	if att.Status.Phase != v1alpha1.PhaseReady || att.Status.TotalIPs != 8 {
		t.Fatalf("expected Ready with 8 IPs, got phase=%s totalIPs=%d", att.Status.Phase, att.Status.TotalIPs)
	}
	if fakeGCE.AddCalls != 1 {
		t.Fatalf("expected 1 GCE AddDynamicNIC call, got %d", fakeGCE.AddCalls)
	}

	// 2. Warm reuse: claim-2 arrives while node-1 still has 8 free IPs -> must NOT attach a 2nd Node.
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-2"}}); err != nil {
		t.Fatalf("provisioner claim-2 failed: %v", err)
	}
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 1 {
		t.Fatalf("expected still 1 attachment for warm reuse, got %d", len(attList.Items))
	}

	// 3. Scale-out: simulate node-1's attachment being completely full (AllocatedClaims == TotalIPs).
	att.Status.AllocatedClaims = att.Status.TotalIPs
	if err := cl.Status().Update(ctx, &att); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-2"}}); err != nil {
		t.Fatalf("provisioner scale-out failed: %v", err)
	}
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 2 {
		t.Fatalf("expected scale-out to 2 attachments, got %d", len(attList.Items))
	}
}

func TestAttachmentTwoPhaseDrainAndRaceAbort(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)
	subnet := "projects/proj-b/regions/us-central1/subnetworks/subnet-1"

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	node1 := makeNode("node-1", "us-central1-a")
	attName := ipam.AttachmentName("node-1", subnet)

	nodeName := "node-1"
	attAttr := attName
	slice := &resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1-slice"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver:   v1alpha1.DriverName,
			NodeName: &nodeName,
			Pool:     resourcev1.ResourcePool{Name: "node-1", Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{
				{
					Name: "nic0-v2-10-200-0-0",
					Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
						v1alpha1.AttrAttachment: {StringValue: &attAttr},
					},
				},
			},
		},
	}

	att := &v1alpha1.DynamicNICAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       attName,
			Finalizers: []string{v1alpha1.FinalizerName},
		},
		Spec: v1alpha1.DynamicNICAttachmentSpec{
			NodeName:           "node-1",
			Project:            "cluster-proj",
			Zone:               "us-central1-a",
			InstanceName:       "node-1",
			ParentNIC:          "nic0",
			VLANID:             2,
			Subnetwork:         subnet,
			AliasPrefixLength:  29,
			IdleTimeoutSeconds: 60,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.DynamicNICAttachment{}).
		WithObjects(node1, att, slice).
		Build()

	fakeGCE := gcp.NewFakeComputeClient()
	attRec := &AttachmentReconciler{
		Client:  cl,
		Compute: fakeGCE,
		Now:     func() time.Time { return now },
	}

	// Attach -> Ready.
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}

	// Advance clock past idle timeout (61s) with 0 claims -> should enter Draining.
	now = now.Add(61 * time.Second)
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: attName}, att); err != nil {
		t.Fatal(err)
	}
	if att.Status.Phase != v1alpha1.PhaseDraining {
		t.Fatalf("expected Draining phase, got %s", att.Status.Phase)
	}

	// While ResourceSlice still publishes device, Reconcile must stay Draining and NOT delete GCE NIC.
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	if fakeGCE.DeleteCalls != 0 {
		t.Fatalf("must not delete GCE NIC while ResourceSlice still advertises device")
	}

	// Simulate a Claim racing in during Draining -> must abort drain back to Ready.
	racedClaim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "raced-claim"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{
						{
							Request: "nic",
							Driver:  v1alpha1.DriverName,
							Pool:    "node-1",
							Device:  "nic0-v2-10-200-0-0",
						},
					},
				},
			},
		},
	}
	if err := cl.Create(ctx, racedClaim); err != nil {
		t.Fatal(err)
	}
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: attName}, att); err != nil {
		t.Fatal(err)
	}
	if att.Status.Phase != v1alpha1.PhaseReady {
		t.Fatalf("expected drain abort back to Ready, got %s", att.Status.Phase)
	}

	// Remove racedClaim, advance clock, withdraw ResourceSlice -> Draining -> Detaching -> Deleted!
	if err := cl.Delete(ctx, racedClaim); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	// Withdraw device from ResourceSlice (simulating Node Agent response to Draining).
	if err := cl.Delete(ctx, slice); err != nil {
		t.Fatal(err)
	}
	// Draining -> Detaching.
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	// Detaching -> Delete GCE NIC + delete CR.
	if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: attName}}); err != nil {
		t.Fatal(err)
	}
	if fakeGCE.DeleteCalls != 1 {
		t.Fatalf("expected 1 GCE DeleteDynamicNIC call, got %d", fakeGCE.DeleteCalls)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: attName}, att); err == nil {
		t.Fatalf("expected DynamicNICAttachment to be deleted")
	}
}

func TestOrphanGCReapsUntrackedNICs(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)
	node1 := makeNode("node-1", "us-central1-a")

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node1).Build()
	fakeGCE := gcp.NewFakeComputeClient()

	// Pre-seed an untracked dynamic NIC directly on GCE.
	_, err := fakeGCE.AddDynamicNIC(ctx, gcp.AddDynamicNICRequest{
		Project:           "cluster-proj",
		Zone:              "us-central1-a",
		InstanceName:      "node-1",
		ParentNIC:         "nic0",
		VLANID:            99,
		Subnetwork:        "projects/proj-b/regions/us-central1/subnetworks/subnet-1",
		AliasPrefixLength: 29,
	})
	if err != nil {
		t.Fatal(err)
	}

	gcDry := &OrphanGC{Client: cl, Compute: fakeGCE, ReapUntrackedNICs: false}
	if err := gcDry.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if fakeGCE.DeleteCalls != 0 {
		t.Fatalf("expected 0 deletes when ReapUntrackedNICs=false")
	}

	gcReap := &OrphanGC{Client: cl, Compute: fakeGCE, ReapUntrackedNICs: true}
	if err := gcReap.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if fakeGCE.DeleteCalls != 1 {
		t.Fatalf("expected 1 delete when ReapUntrackedNICs=true, got %d", fakeGCE.DeleteCalls)
	}
}

func TestProvisionerMultiVPCPodColocation(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)
	sub1 := "projects/proj-a/regions/us-central1/subnetworks/vpc-extra-1"
	sub2 := "projects/proj-a/regions/us-central1/subnetworks/vpc-extra-2"

	node1 := makeNode("node-1", "us-central1-a")
	node2 := makeNode("node-2", "us-central1-a")
	dc1 := makeDeviceClass(t, "vpc-extra-1", sub1, 29)
	dc2 := makeDeviceClass(t, "vpc-extra-2", sub2, 29)

	// Pod A -> vpc-extra-1, Pod B -> vpc-extra-2, Pod C -> BOTH vpc-extra-1 & vpc-extra-2.
	claimA := makePendingClaim("default", "pod-a-vpc1", "vpc-extra-1")
	claimB := makePendingClaim("default", "pod-b-vpc2", "vpc-extra-2")

	podC := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-c",
			UID:       types.UID("uid-pod-c"),
		},
	}
	claimC1 := makePendingClaim("default", "pod-c-vpc1", "vpc-extra-1")
	claimC1.OwnerReferences = []metav1.OwnerReference{{Kind: "Pod", Name: "pod-c", UID: podC.UID}}
	claimC2 := makePendingClaim("default", "pod-c-vpc2", "vpc-extra-2")
	claimC2.OwnerReferences = []metav1.OwnerReference{{Kind: "Pod", Name: "pod-c", UID: podC.UID}}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.DynamicNICAttachment{}).
		WithObjects(node1, node2, dc1, dc2, podC, claimA, claimB, claimC1, claimC2).
		Build()

	fakeGCE := gcp.NewFakeComputeClient()
	prov := &ProvisionerReconciler{Client: cl, MaxDynamicNICsPerNode: 10}
	attRec := &AttachmentReconciler{Client: cl, Compute: fakeGCE}

	// Pod A attaches vpc-extra-1 on node-1; Pod B attaches vpc-extra-2 on node-2.
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "pod-a-vpc1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "pod-b-vpc2"}}); err != nil {
		t.Fatal(err)
	}
	var attList v1alpha1.DynamicNICAttachmentList
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 2 {
		t.Fatalf("expected 2 attachments after Pod A + Pod B, got %d", len(attList.Items))
	}
	for _, a := range attList.Items {
		if _, err := attRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: a.Name}}); err != nil {
			t.Fatal(err)
		}
	}

	// Now Pod C reconciles: neither node has BOTH vpc-extra-1 and vpc-extra-2 yet.
	// Provisioner must co-locate by attaching the missing subnetwork onto one of the existing nodes (node-1).
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "pod-c-vpc1"}}); err != nil {
		t.Fatal(err)
	}
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 3 {
		t.Fatalf("expected 3rd co-located attachment for Pod C, got %d", len(attList.Items))
	}
	// Verify node-1 now has both sub1 and sub2 with distinct VLAN IDs.
	node1Subs := map[string]int64{}
	for _, a := range attList.Items {
		if a.Spec.NodeName == "node-1" {
			node1Subs[a.Spec.Subnetwork] = a.Spec.VLANID
		}
	}
	if len(node1Subs) != 2 || node1Subs[sub1] == node1Subs[sub2] {
		t.Fatalf("expected node-1 to co-locate both subnetworks with distinct VLANs, got %v", node1Subs)
	}
}

func TestDataplaneV2DetectionAndParentNICSelection(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)
	sub1 := "projects/proj-a/regions/us-central1/subnetworks/vpc-extra-1"

	nodeSingleNIC := makeNode("node-default-1", "us-central1-a")
	nodeMultiNIC := makeNode("node-multinic-2", "us-central1-a")
	anetdDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "anetd"},
	}
	dc1 := makeDeviceClass(t, "vpc-extra-1", sub1, 29)
	claim1 := makePendingClaim("default", "claim-dpv2", "vpc-extra-1")

	// Case 1: Dataplane V2 detected + node-multinic-2 has nic1 -> must auto-select nic1 on node-multinic-2!
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.DynamicNICAttachment{}).
		WithObjects(nodeSingleNIC, nodeMultiNIC, anetdDS, dc1, claim1).
		Build()

	fakeGCE := gcp.NewFakeComputeClient()
	fakeGCE.ParentNICsByInstance = map[string][]string{
		"node-default-1":  {"nic0"},
		"node-multinic-2": {"nic0", "nic1"},
	}

	prov := &ProvisionerReconciler{
		Client:                cl,
		APIReader:             cl,
		Compute:               fakeGCE,
		MaxDynamicNICsPerNode: 10,
		DataplaneV2Mode:       DPv2ModeAuto,
		SecondaryParentNIC:    "nic1",
		TCXFallback:           false,
	}
	if _, err := prov.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-dpv2"}}); err != nil {
		t.Fatal(err)
	}
	var attList v1alpha1.DynamicNICAttachmentList
	if err := cl.List(ctx, &attList); err != nil {
		t.Fatal(err)
	}
	if len(attList.Items) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(attList.Items))
	}
	if attList.Items[0].Spec.NodeName != "node-multinic-2" || attList.Items[0].Spec.ParentNIC != "nic1" {
		t.Fatalf("expected attachment on node-multinic-2 with parentNIC=nic1, got node=%s parentNIC=%s",
			attList.Items[0].Spec.NodeName, attList.Items[0].Spec.ParentNIC)
	}

	// Case 2: Dataplane V2 detected + NO node has nic1 + TCXFallback=false -> must NOT create attachment (requeues).
	cl2 := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.DynamicNICAttachment{}).
		WithObjects(nodeSingleNIC, anetdDS, dc1, claim1.DeepCopy()).
		Build()
	fakeGCE2 := gcp.NewFakeComputeClient()
	provNoFallback := &ProvisionerReconciler{
		Client:             cl2,
		APIReader:          cl2,
		Compute:            fakeGCE2,
		DataplaneV2Mode:    DPv2ModeAuto,
		SecondaryParentNIC: "nic1",
		TCXFallback:        false,
	}
	res, err := provNoFallback.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-dpv2"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected requeue when DPv2 has no nic1 and TCXFallback=false")
	}
	if err := cl2.List(ctx, &attList); err != nil || len(attList.Items) != 0 {
		t.Fatalf("expected 0 attachments without fallback, got %d", len(attList.Items))
	}

	// Case 3: Dataplane V2 detected + NO node has nic1 + TCXFallback=true -> falls back to nic0!
	provWithFallback := &ProvisionerReconciler{
		Client:             cl2,
		APIReader:          cl2,
		Compute:            fakeGCE2,
		DataplaneV2Mode:    DPv2ModeAuto,
		SecondaryParentNIC: "nic1",
		TCXFallback:        true,
	}
	if _, err := provWithFallback.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-dpv2"}}); err != nil {
		t.Fatal(err)
	}
	if err := cl2.List(ctx, &attList); err != nil || len(attList.Items) != 1 {
		t.Fatalf("expected 1 fallback attachment, got %d", len(attList.Items))
	}
	if attList.Items[0].Spec.ParentNIC != "nic0" {
		t.Fatalf("expected fallback parentNIC=nic0, got %s", attList.Items[0].Spec.ParentNIC)
	}
}
