package dra

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
)

type fakeMetadata struct {
	parent *gcp.MetadataNIC
	vlan   *gcp.MetadataVLANInterface
}

func (f *fakeMetadata) LookupDynamicNIC(_ context.Context, _ string, _ int64) (*gcp.MetadataNIC, *gcp.MetadataVLANInterface, error) {
	return f.parent, f.vlan, nil
}

func TestBuildDriverResources(t *testing.T) {
	atts := []v1alpha1.DynamicNICAttachment{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "dnic-node1-a"},
			Spec: v1alpha1.DynamicNICAttachmentSpec{
				NodeName:   "node-1",
				ParentNIC:  "nic0",
				VLANID:     42,
				Subnetwork: "projects/proj-b/regions/us-central1/subnetworks/subnet-1",
			},
			Status: v1alpha1.DynamicNICAttachmentStatus{
				Phase:      v1alpha1.PhaseReady,
				Network:    "projects/proj-b/global/networks/vpc-b",
				AliasCIDRs: []string{"10.200.0.32/29"},
			},
		},
		{
			// Draining attachment must be omitted from ResourceSlice.
			ObjectMeta: metav1.ObjectMeta{Name: "dnic-node1-draining"},
			Spec: v1alpha1.DynamicNICAttachmentSpec{
				NodeName:   "node-1",
				ParentNIC:  "nic0",
				VLANID:     43,
				Subnetwork: "projects/proj-c/regions/us-central1/subnetworks/subnet-2",
			},
			Status: v1alpha1.DynamicNICAttachmentStatus{
				Phase:      v1alpha1.PhaseDraining,
				AliasCIDRs: []string{"10.201.0.0/29"},
			},
		},
	}

	res, err := BuildDriverResources("node-1", atts)
	if err != nil {
		t.Fatalf("BuildDriverResources failed: %v", err)
	}
	pool, ok := res.Pools["node-1"]
	if !ok {
		t.Fatalf("missing pool for node-1")
	}
	if len(pool.Slices) != 1 || len(pool.Slices[0].Devices) != 8 {
		t.Fatalf("expected 1 slice with 8 devices, got %d slices", len(pool.Slices))
	}

	dev0 := pool.Slices[0].Devices[0]
	if dev0.Name != "nic0-v42-10-200-0-32" {
		t.Fatalf("unexpected device name: %s", dev0.Name)
	}
	if got := *dev0.Attributes[v1alpha1.AttrProject].StringValue; got != "proj-b" {
		t.Fatalf("unexpected project attr: %s", got)
	}
	if got := *dev0.Attributes[v1alpha1.AttrSubnetwork].StringValue; got != "subnet-1" {
		t.Fatalf("unexpected subnetwork attr: %s", got)
	}
	if got := *dev0.Attributes[v1alpha1.AttrNetwork].StringValue; got != "vpc-b" {
		t.Fatalf("unexpected network attr: %s", got)
	}
	if got := *dev0.Attributes[v1alpha1.AttrVLAN].IntValue; got != 42 {
		t.Fatalf("unexpected vlan attr: %d", got)
	}

	// Verify all StringValues comply with DRA's 64-char limit.
	for _, dev := range pool.Slices[0].Devices {
		for k, attr := range dev.Attributes {
			if attr.StringValue != nil && len(*attr.StringValue) > 64 {
				t.Fatalf("attribute %s exceeds 64 chars: %q", k, *attr.StringValue)
			}
		}
	}
}

func TestPrepareAndUnprepareResourceClaims(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	_ = resourcev1.AddToScheme(scheme)

	att := &v1alpha1.DynamicNICAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "dnic-node1-a"},
		Spec: v1alpha1.DynamicNICAttachmentSpec{
			NodeName:   "node-1",
			ParentNIC:  "nic0",
			VLANID:     42,
			Subnetwork: "projects/proj-b/regions/us-central1/subnetworks/subnet-1",
		},
		Status: v1alpha1.DynamicNICAttachmentStatus{
			Phase:     v1alpha1.PhaseReady,
			GatewayIP: "10.200.0.1",
			MTU:       1460,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(att).Build()

	plugin := &Plugin{
		NodeName:   "node-1",
		KubeClient: cl,
		Store:      store,
		Metadata: &fakeMetadata{
			parent: &gcp.MetadataNIC{MAC: "42:01:0a:80:00:02"},
			vlan: &gcp.MetadataVLANInterface{
				VLAN:       42,
				MAC:        "42:01:0a:c8:00:05",
				Gateway:    "10.200.0.1",
				Subnetmask: "255.255.255.0",
				MTU:        1460,
			},
		},
	}

	rawCfg, _ := json.Marshal(&v1alpha1.VPCAttachmentConfig{
		Subnetwork:    "projects/proj-b/regions/us-central1/subnetworks/subnet-1",
		InterfaceName: "vpcb0",
		IPVLanMode:    "l2",
		Routes:        []v1alpha1.RouteSpec{{Dst: "10.210.0.0/16"}},
	})

	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "claim-1",
			UID:       types.UID("claim-uid-1"),
		},
		Status: resourcev1.ResourceClaimStatus{
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{
				{Resource: "pods", Name: "pod-1", UID: types.UID("pod-uid-1")},
			},
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{
						{
							Request: "nic",
							Driver:  v1alpha1.DriverName,
							Pool:    "node-1",
							Device:  "nic0-v42-10-200-0-35",
						},
					},
					Config: []resourcev1.DeviceAllocationConfiguration{
						{
							Source:   resourcev1.AllocationConfigSourceClass,
							Requests: []string{"nic"},
							DeviceConfiguration: resourcev1.DeviceConfiguration{
								Opaque: &resourcev1.OpaqueDeviceConfiguration{
									Driver:     v1alpha1.DriverName,
									Parameters: runtime.RawExtension{Raw: rawCfg},
								},
							},
						},
					},
				},
			},
		},
	}

	res, err := plugin.PrepareResourceClaims(ctx, []*resourcev1.ResourceClaim{claim})
	if err != nil {
		t.Fatalf("PrepareResourceClaims error: %v", err)
	}
	if res[claim.UID].Err != nil {
		t.Fatalf("claim prepare failed: %v", res[claim.UID].Err)
	}

	ifaces, err := store.ListByPodUID("pod-uid-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ifaces) != 1 {
		t.Fatalf("expected 1 prepared interface for pod-uid-1, got %d", len(ifaces))
	}
	got := ifaces[0]
	if got.IP != "10.200.0.35" || got.InterfaceName != "vpcb0" || got.PrefixLen != 24 || got.ParentMAC != "42:01:0a:80:00:02" || got.VLANMAC != "42:01:0a:c8:00:05" {
		t.Fatalf("unexpected prepared interface: %+v", got)
	}

	unprep, err := plugin.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{
		{UID: claim.UID, NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-1"}},
	})
	if err != nil || unprep[claim.UID] != nil {
		t.Fatalf("UnprepareResourceClaims failed: err=%v claimErr=%v", err, unprep[claim.UID])
	}
	ifaces, err = store.ListByPodUID("pod-uid-1")
	if err != nil || len(ifaces) != 0 {
		t.Fatalf("expected 0 interfaces after unprepare, got %d (err=%v)", len(ifaces), err)
	}
}
