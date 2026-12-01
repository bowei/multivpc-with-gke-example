package netns

import (
	"sync"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
)

// HostVLANSpec describes the host-side 802.1Q VLAN link anchored to a GCE parent vNIC.
type HostVLANSpec struct {
	ParentNIC string // e.g. "nic0"
	ParentMAC string // MAC address of parent vNIC (from GCE Metadata Server)
	VLANID    int64  // 2..255
	VLANMAC   string // GCE-assigned MAC for the dynamic NIC
	MTU       int32
}

// PodInterfaceSpec describes one per-Pod ipvlan interface created from a host VLAN link.
type PodInterfaceSpec struct {
	HostVLANSpec
	InterfaceName string // Desired name inside Pod netns (e.g. "net1")
	IP            string // Alias IPv4 address allocated to this Pod
	PrefixLen     int    // Subnet mask prefix length (or 32 in L3 mode)
	GatewayIP     string // Target VPC subnet gateway IP
	IPVLanMode    string // "l2", "l3", or "l3s"
	Routes        []v1alpha1.RouteSpec
}

// Plumber abstracts Linux host VLAN and Pod netns ipvlan/routing operations.
type Plumber interface {
	EnsureHostVLAN(spec HostVLANSpec) (string, error)
	DeleteHostVLAN(parentNIC, parentMAC string, vlanID int64) error
	AttachPodInterface(netnsPath string, spec PodInterfaceSpec) error
}

// FakePlumber records calls in memory for unit tests.
type FakePlumber struct {
	mu           sync.Mutex
	HostVLANs    []HostVLANSpec
	DeletedVLANs []int64
	AttachedPods []AttachedCall
	AttachErr    error
}

// AttachedCall records one AttachPodInterface invocation.
type AttachedCall struct {
	NetnsPath string
	Spec      PodInterfaceSpec
}

func (f *FakePlumber) EnsureHostVLAN(spec HostVLANSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.HostVLANs = append(f.HostVLANs, spec)
	return "eth0.vlan", nil
}

func (f *FakePlumber) DeleteHostVLAN(_, _ string, vlanID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DeletedVLANs = append(f.DeletedVLANs, vlanID)
	return nil
}

func (f *FakePlumber) AttachPodInterface(netnsPath string, spec PodInterfaceSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.AttachErr != nil {
		return f.AttachErr
	}
	f.AttachedPods = append(f.AttachedPods, AttachedCall{NetnsPath: netnsPath, Spec: spec})
	return nil
}
