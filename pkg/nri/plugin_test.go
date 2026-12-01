package nri

import (
	"context"
	"path/filepath"
	"testing"

	nriapi "github.com/containerd/nri/pkg/api"

	"github.com/bowei/gke-vm-vpc-span/pkg/dra"
	"github.com/bowei/gke-vm-vpc-span/pkg/netns"
)

func TestRunPodSandboxAttachesPreparedInterfaces(t *testing.T) {
	store, err := dra.OpenStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.Put(dra.PreparedClaim{
		ClaimUID: "claim-1",
		PodUIDs:  []string{"pod-uid-123"},
		Interfaces: []netns.PodInterfaceSpec{
			{
				HostVLANSpec: netns.HostVLANSpec{
					ParentNIC: "nic0",
					ParentMAC: "42:01:0a:80:00:02",
					VLANID:    42,
					VLANMAC:   "42:01:0a:c8:00:05",
					MTU:       1460,
				},
				InterfaceName: "net1",
				IP:            "10.200.0.32",
				PrefixLen:     24,
				GatewayIP:     "10.200.0.1",
				IPVLanMode:    "l2",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	fakePlumber := &netns.FakePlumber{}
	plugin := &Plugin{
		Store:   store,
		Plumber: fakePlumber,
	}

	// Pod with matching UID gets interface plumbed.
	pod := &nriapi.PodSandbox{
		Name:      "demo-pod",
		Namespace: "default",
		Uid:       "pod-uid-123",
		Linux: &nriapi.LinuxPodSandbox{
			Namespaces: []*nriapi.LinuxNamespace{
				{Type: "network", Path: "/var/run/netns/cni-abc"},
			},
		},
	}
	if err := plugin.RunPodSandbox(context.Background(), pod); err != nil {
		t.Fatalf("RunPodSandbox failed: %v", err)
	}
	if len(fakePlumber.AttachedPods) != 1 {
		t.Fatalf("expected 1 AttachPodInterface call, got %d", len(fakePlumber.AttachedPods))
	}
	call := fakePlumber.AttachedPods[0]
	if call.NetnsPath != "/var/run/netns/cni-abc" || call.Spec.IP != "10.200.0.32" || call.Spec.InterfaceName != "net1" {
		t.Fatalf("unexpected attach call: %+v", call)
	}

	// Unrelated Pod is a no-op.
	other := &nriapi.PodSandbox{Name: "other", Namespace: "default", Uid: "pod-uid-999"}
	if err := plugin.RunPodSandbox(context.Background(), other); err != nil {
		t.Fatalf("unexpected error for unrelated pod: %v", err)
	}
	if len(fakePlumber.AttachedPods) != 1 {
		t.Fatalf("unrelated pod should not trigger AttachPodInterface")
	}
}
