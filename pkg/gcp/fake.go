package gcp

import (
	"context"
	"fmt"
	"net/netip"
	"sync"

	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// FakeComputeClient is an in-memory ComputeClient implementation for unit and integration tests.
type FakeComputeClient struct {
	mu                   sync.Mutex
	instances            map[string]map[string]DynamicNICInfo // key: project/zone/instance -> nicName -> info
	ParentNICsByInstance map[string][]string                  // optional key: instanceName -> ["nic0", "nic1"]
	nextBlockIdx         uint32
	AddCalls             int
	DeleteCalls          int
	AddErr               error
	DeleteErr            error
}

// NewFakeComputeClient creates a new FakeComputeClient with deterministic IP allocation starting at 10.200.0.0.
func NewFakeComputeClient() *FakeComputeClient {
	return &FakeComputeClient{
		instances: make(map[string]map[string]DynamicNICInfo),
	}
}

func instKey(project, zone, instance string) string {
	return fmt.Sprintf("%s/%s/%s", project, zone, instance)
}

func (f *FakeComputeClient) AddDynamicNIC(_ context.Context, req AddDynamicNICRequest) (*DynamicNICInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.AddCalls++
	if f.AddErr != nil {
		return nil, f.AddErr
	}

	key := instKey(req.Project, req.Zone, req.InstanceName)
	if f.instances[key] == nil {
		f.instances[key] = make(map[string]DynamicNICInfo)
	}
	nicName := fmt.Sprintf("%s.%d", req.ParentNIC, req.VLANID)
	if existing, ok := f.instances[key][nicName]; ok {
		cp := existing
		return &cp, nil
	}

	prefixLen := req.AliasPrefixLength
	if prefixLen == 0 {
		prefixLen = 27
	}
	blockSize := uint32(1) << (32 - prefixLen)
	base := uint32(10)<<24 | uint32(200)<<16 | (f.nextBlockIdx * blockSize)
	f.nextBlockIdx++

	aliasAddr := netip.AddrFrom4([4]byte{
		byte(base >> 24),
		byte(base >> 16),
		byte(base >> 8),
		byte(base),
	})
	primaryBase := uint32(10)<<24 | uint32(199)<<16 | uint32(req.VLANID)
	primaryAddr := netip.AddrFrom4([4]byte{
		byte(primaryBase >> 24),
		byte(primaryBase >> 16),
		byte(primaryBase >> 8),
		byte(primaryBase),
	})

	subRef, _ := ipam.ParseSubnetwork(req.Subnetwork)
	networkURI := fmt.Sprintf("projects/%s/global/networks/vpc-%s", subRef.Project, subRef.Name)

	info := DynamicNICInfo{
		Name:       nicName,
		ParentNIC:  req.ParentNIC,
		VLANID:     req.VLANID,
		Network:    networkURI,
		Subnetwork: req.Subnetwork,
		PrimaryIP:  primaryAddr.String(),
		GatewayIP:  "10.200.0.1",
		MTU:        1460,
		AliasCIDRs: []string{fmt.Sprintf("%s/%d", aliasAddr.String(), prefixLen)},
	}
	f.instances[key][nicName] = info
	return &info, nil
}

func (f *FakeComputeClient) DeleteDynamicNIC(_ context.Context, project, zone, instanceName, nicName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.DeleteCalls++
	if f.DeleteErr != nil {
		return f.DeleteErr
	}
	key := instKey(project, zone, instanceName)
	if m, ok := f.instances[key]; ok {
		delete(m, nicName)
	}
	return nil
}

func (f *FakeComputeClient) ListDynamicNICs(_ context.Context, project, zone, instanceName string) ([]DynamicNICInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := instKey(project, zone, instanceName)
	m := f.instances[key]
	out := make([]DynamicNICInfo, 0, len(m))
	for _, info := range m {
		out = append(out, info)
	}
	return out, nil
}

func (f *FakeComputeClient) ListParentNICs(_ context.Context, _, _, instanceName string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.ParentNICsByInstance != nil {
		if nics, ok := f.ParentNICsByInstance[instanceName]; ok {
			cp := make([]string, len(nics))
			copy(cp, nics)
			return cp, nil
		}
	}
	return []string{"nic0"}, nil
}
