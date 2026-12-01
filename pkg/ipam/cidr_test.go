package ipam

import (
	"testing"
)

func TestParseSubnetwork(t *testing.T) {
	cases := []struct {
		in      string
		project string
		region  string
		name    string
		wantErr bool
	}{
		{
			in:      "projects/proj-b/regions/us-central1/subnetworks/subnet-1",
			project: "proj-b",
			region:  "us-central1",
			name:    "subnet-1",
		},
		{
			in:      "https://www.googleapis.com/compute/v1/projects/proj-b/regions/us-west1/subnetworks/my-sub",
			project: "proj-b",
			region:  "us-west1",
			name:    "my-sub",
		},
		{
			in:      "invalid/path",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		got, err := ParseSubnetwork(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseSubnetwork(%q): expected error, got nil", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseSubnetwork(%q): unexpected error: %v", tc.in, err)
		}
		if got.Project != tc.project || got.Region != tc.region || got.Name != tc.name {
			t.Fatalf("ParseSubnetwork(%q) = %+v, want (%s,%s,%s)", tc.in, got, tc.project, tc.region, tc.name)
		}
	}
}

func TestParseProviderID(t *testing.T) {
	ref, err := ParseProviderID("gce://my-proj/us-central1-a/gke-cluster-pool-abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Project != "my-proj" || ref.Zone != "us-central1-a" || ref.Name != "gke-cluster-pool-abc" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	if _, err := ParseProviderID("aws:///us-east-1a/i-123"); err == nil {
		t.Fatalf("expected error for non-GCE providerID")
	}
}

func TestExpandCIDRsAndDeviceName(t *testing.T) {
	ips, err := ExpandCIDRs([]string{"10.20.0.32/29"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ips) != 8 {
		t.Fatalf("expected 8 IPs for /29, got %d", len(ips))
	}
	if ips[0] != "10.20.0.32" || ips[7] != "10.20.0.39" {
		t.Fatalf("unexpected bounds: %v", ips)
	}

	dev := DeviceName("nic0", 42, ips[3])
	if dev != "nic0-v42-10-20-0-35" {
		t.Fatalf("unexpected device name: %s", dev)
	}
	parsed, err := ParseDeviceName(dev)
	if err != nil {
		t.Fatalf("ParseDeviceName failed: %v", err)
	}
	if parsed.ParentNIC != "nic0" || parsed.VLANID != 42 || parsed.IP != "10.20.0.35" {
		t.Fatalf("unexpected parsed device: %+v", parsed)
	}
}

func TestAttachmentNameLength(t *testing.T) {
	longNode := "gke-very-long-cluster-name-default-pool-1234567890-abcdef1234567890"
	name := AttachmentName(longNode, "projects/p/regions/us-central1/subnetworks/s")
	if len(name) > 63 {
		t.Fatalf("AttachmentName exceeded 63 chars: len=%d (%s)", len(name), name)
	}
	if name != AttachmentName(longNode, "projects/p/regions/us-central1/subnetworks/s") {
		t.Fatalf("AttachmentName not deterministic")
	}
}
