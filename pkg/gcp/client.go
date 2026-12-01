package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"

	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// AddDynamicNICRequest describes a GCE Dynamic NIC + Alias IP attachment request.
type AddDynamicNICRequest struct {
	Project             string
	Zone                string
	InstanceName        string
	ParentNIC           string
	VLANID              int64
	Subnetwork          string
	AliasPrefixLength   int32
	SubnetworkRangeName string
}

// DynamicNICInfo captures observed GCE properties of a Dynamic NIC.
type DynamicNICInfo struct {
	Name          string
	ParentNIC     string
	VLANID        int64
	Network       string
	Subnetwork    string
	PrimaryIP     string
	GatewayIP     string
	MTU           int32
	AliasCIDRs    []string
}

// ComputeClient abstracts GCE Compute Engine API calls for Dynamic NIC management.
type ComputeClient interface {
	AddDynamicNIC(ctx context.Context, req AddDynamicNICRequest) (*DynamicNICInfo, error)
	DeleteDynamicNIC(ctx context.Context, project, zone, instanceName, nicName string) error
	ListDynamicNICs(ctx context.Context, project, zone, instanceName string) ([]DynamicNICInfo, error)
	ListParentNICs(ctx context.Context, project, zone, instanceName string) ([]string, error)
}

// GCEComputeClient implements ComputeClient using google.golang.org/api/compute/v1.
type GCEComputeClient struct {
	svc *compute.Service
}

// NewGCEComputeClient constructs a GCEComputeClient using Application Default Credentials (Workload Identity).
func NewGCEComputeClient(ctx context.Context) (*GCEComputeClient, error) {
	svc, err := compute.NewService(ctx)
	if err != nil {
		return nil, fmt.Errorf("create compute v1 service: %w", err)
	}
	return &GCEComputeClient{svc: svc}, nil
}

// AddDynamicNIC attaches a Dynamic NIC with an Alias IP CIDR range to a running VM.
// If the Dynamic NIC (<parentNIC>.<vlanID>) already exists on the instance, it returns the existing info idempotently.
func (c *GCEComputeClient) AddDynamicNIC(ctx context.Context, req AddDynamicNICRequest) (*DynamicNICInfo, error) {
	expectedName := fmt.Sprintf("%s.%d", req.ParentNIC, req.VLANID)

	// Idempotency check: inspect instance first in case a previous call succeeded before status was persisted.
	existing, err := c.findDynamicNIC(ctx, req.Project, req.Zone, req.InstanceName, expectedName)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		existingRef, err1 := ipam.ParseSubnetwork(existing.Subnetwork)
		reqRef, err2 := ipam.ParseSubnetwork(req.Subnetwork)
		if err1 == nil && err2 == nil && existingRef.Canonical != reqRef.Canonical {
			return nil, fmt.Errorf("VLAN conflict: dynamic NIC %s on %s already belongs to subnetwork %s, requested %s",
				expectedName, req.InstanceName, existingRef.Canonical, reqRef.Canonical)
		}
		c.enrichFromSubnetwork(ctx, existing)
		return existing, nil
	}

	nicSpec := &compute.NetworkInterface{
		ParentNicName: req.ParentNIC,
		Vlan:          req.VLANID,
		Subnetwork:    req.Subnetwork,
	}
	if req.AliasPrefixLength > 0 {
		nicSpec.AliasIpRanges = []*compute.AliasIpRange{
			{
				IpCidrRange:         fmt.Sprintf("/%d", req.AliasPrefixLength),
				SubnetworkRangeName: req.SubnetworkRangeName,
			},
		}
	}

	op, err := c.svc.Instances.AddNetworkInterface(req.Project, req.Zone, req.InstanceName, nicSpec).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("gce addNetworkInterface %s on %s: %w", expectedName, req.InstanceName, err)
	}
	if err := c.waitZoneOp(ctx, req.Project, req.Zone, op.Name); err != nil {
		return nil, fmt.Errorf("wait addNetworkInterface %s on %s: %w", expectedName, req.InstanceName, err)
	}

	info, err := c.findDynamicNIC(ctx, req.Project, req.Zone, req.InstanceName, expectedName)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("dynamic NIC %s not found on instance %s after successful attach", expectedName, req.InstanceName)
	}
	c.enrichFromSubnetwork(ctx, info)
	return info, nil
}

// DeleteDynamicNIC removes a Dynamic NIC from a running VM. Treats 404 as already deleted.
func (c *GCEComputeClient) DeleteDynamicNIC(ctx context.Context, project, zone, instanceName, nicName string) error {
	op, err := c.svc.Instances.DeleteNetworkInterface(project, zone, instanceName, nicName).Context(ctx).Do()
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("gce deleteNetworkInterface %s on %s: %w", nicName, instanceName, err)
	}
	if err := c.waitZoneOp(ctx, project, zone, op.Name); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("wait deleteNetworkInterface %s on %s: %w", nicName, instanceName, err)
	}
	return nil
}

// ListDynamicNICs lists all Dynamic NICs (Vlan > 0) currently attached to the given VM instance.
func (c *GCEComputeClient) ListDynamicNICs(ctx context.Context, project, zone, instanceName string) ([]DynamicNICInfo, error) {
	inst, err := c.svc.Instances.Get(project, zone, instanceName).Context(ctx).Do()
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gce instances.get %s: %w", instanceName, err)
	}
	var out []DynamicNICInfo
	for _, nic := range inst.NetworkInterfaces {
		if nic.Vlan == 0 && nic.ParentNicName == "" {
			continue
		}
		out = append(out, networkInterfaceToInfo(nic))
	}
	return out, nil
}

// ListParentNICs lists all static (non-VLAN) parent vNIC names attached to the VM instance (e.g. ["nic0", "nic1"]).
func (c *GCEComputeClient) ListParentNICs(ctx context.Context, project, zone, instanceName string) ([]string, error) {
	inst, err := c.svc.Instances.Get(project, zone, instanceName).Context(ctx).Do()
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gce instances.get %s: %w", instanceName, err)
	}
	var out []string
	for _, nic := range inst.NetworkInterfaces {
		if nic.Vlan != 0 || nic.ParentNicName != "" {
			continue
		}
		if nic.Name != "" {
			out = append(out, nic.Name)
		}
	}
	return out, nil
}

func (c *GCEComputeClient) findDynamicNIC(ctx context.Context, project, zone, instanceName, nicName string) (*DynamicNICInfo, error) {
	nics, err := c.ListDynamicNICs(ctx, project, zone, instanceName)
	if err != nil {
		return nil, err
	}
	for i := range nics {
		if nics[i].Name == nicName {
			return &nics[i], nil
		}
	}
	return nil, nil
}

func (c *GCEComputeClient) enrichFromSubnetwork(ctx context.Context, info *DynamicNICInfo) {
	ref, err := ipam.ParseSubnetwork(info.Subnetwork)
	if err != nil {
		return
	}
	sub, err := c.svc.Subnetworks.Get(ref.Project, ref.Region, ref.Name).Context(ctx).Do()
	if err != nil {
		return
	}
	if sub.GatewayAddress != "" {
		info.GatewayIP = sub.GatewayAddress
	}
	if info.Network == "" && sub.Network != "" {
		info.Network = sub.Network
	}
}

func (c *GCEComputeClient) waitZoneOp(ctx context.Context, project, zone, opName string) error {
	for {
		op, err := c.svc.ZoneOperations.Wait(project, zone, opName).Context(ctx).Do()
		if err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				var msgs []string
				for _, e := range op.Error.Errors {
					msgs = append(msgs, fmt.Sprintf("%s: %s", e.Code, e.Message))
				}
				return errors.New(strings.Join(msgs, "; "))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func networkInterfaceToInfo(nic *compute.NetworkInterface) DynamicNICInfo {
	var cidrs []string
	for _, a := range nic.AliasIpRanges {
		if a.IpCidrRange != "" {
			cidrs = append(cidrs, a.IpCidrRange)
		}
	}
	return DynamicNICInfo{
		Name:       nic.Name,
		ParentNIC:  nic.ParentNicName,
		VLANID:     nic.Vlan,
		Network:    nic.Network,
		Subnetwork: nic.Subnetwork,
		PrimaryIP:  nic.NetworkIP,
		MTU:        1460,
		AliasCIDRs: cidrs,
	}
}

func isNotFound(err error) bool {
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return gerr.Code == http.StatusNotFound
	}
	return false
}
