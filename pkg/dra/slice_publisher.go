package dra

import (
	"fmt"
	"sort"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

const maxDevicesPerSlice = 128

// BuildDriverResources converts all Ready DynamicNICAttachments belonging to nodeName
// into a resourceslice.DriverResources payload with 1 discrete Device per Alias IP slot.
// Attachments in Draining/Detaching/Pending/Failed are omitted so kube-scheduler will not
// allocate new claims to them.
func BuildDriverResources(nodeName string, attachments []v1alpha1.DynamicNICAttachment) (resourceslice.DriverResources, error) {
	// Deterministic ordering by attachment name.
	sorted := make([]v1alpha1.DynamicNICAttachment, 0, len(attachments))
	for _, att := range attachments {
		if att.Spec.NodeName != nodeName {
			continue
		}
		if att.DeletionTimestamp != nil || att.Status.Phase != v1alpha1.PhaseReady {
			continue
		}
		sorted = append(sorted, att)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	var devices []resourcev1.Device
	for _, att := range sorted {
		subRef, err := ipam.ParseSubnetwork(att.Spec.Subnetwork)
		if err != nil {
			return resourceslice.DriverResources{}, fmt.Errorf("attachment %s: %w", att.Name, err)
		}
		ips, err := ipam.ExpandCIDRs(att.Status.AliasCIDRs)
		if err != nil {
			return resourceslice.DriverResources{}, fmt.Errorf("attachment %s expand CIDRs: %w", att.Name, err)
		}

		parentNIC := att.Spec.ParentNIC
		if parentNIC == "" {
			parentNIC = v1alpha1.DefaultParentNIC
		}
		netName := ipam.ParseNetworkName(att.Status.Network)

		for _, ip := range ips {
			proj := truncateAttr(subRef.Project)
			region := truncateAttr(subRef.Region)
			subName := truncateAttr(subRef.Name)
			ipVal := ip
			vlanVal := att.Spec.VLANID
			pNIC := truncateAttr(parentNIC)
			attName := truncateAttr(att.Name)

			attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				v1alpha1.AttrProject:    {StringValue: &proj},
				v1alpha1.AttrRegion:     {StringValue: &region},
				v1alpha1.AttrSubnetwork: {StringValue: &subName},
				v1alpha1.AttrIP:         {StringValue: &ipVal},
				v1alpha1.AttrVLAN:       {IntValue: &vlanVal},
				v1alpha1.AttrParentNIC:  {StringValue: &pNIC},
				v1alpha1.AttrAttachment: {StringValue: &attName},
			}
			if netName != "" {
				n := truncateAttr(netName)
				attrs[v1alpha1.AttrNetwork] = resourcev1.DeviceAttribute{StringValue: &n}
			}

			devices = append(devices, resourcev1.Device{
				Name:       ipam.DeviceName(parentNIC, att.Spec.VLANID, ip),
				Attributes: attrs,
			})
		}
	}

	// Chunk into ResourceSlices of <= 128 devices; always publish at least 1 (possibly empty) slice
	// so Kubernetes clears stale slices when the last attachment drains.
	var slices []resourceslice.Slice
	if len(devices) == 0 {
		slices = []resourceslice.Slice{{Devices: nil}}
	} else {
		for start := 0; start < len(devices); start += maxDevicesPerSlice {
			end := start + maxDevicesPerSlice
			if end > len(devices) {
				end = len(devices)
			}
			slices = append(slices, resourceslice.Slice{
				Devices: devices[start:end],
			})
		}
	}

	return resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			nodeName: {
				Slices: slices,
			},
		},
	}, nil
}

// truncateAttr enforces Kubernetes DRA's 64-character max length on DeviceAttribute.StringValue.
func truncateAttr(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}
