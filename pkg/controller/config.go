package controller

import (
	"encoding/json"
	"fmt"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// ClaimRequestConfig binds a ResourceClaim request name to its resolved VPCAttachmentConfig.
type ClaimRequestConfig struct {
	RequestName   string
	DeviceClass   string
	Config        v1alpha1.VPCAttachmentConfig
	SubnetworkRef ipam.SubnetworkRef
}

// DecodeVPCAttachmentConfig parses an opaque DRA RawExtension into a VPCAttachmentConfig.
func DecodeVPCAttachmentConfig(raw runtime.RawExtension) (*v1alpha1.VPCAttachmentConfig, error) {
	if len(raw.Raw) == 0 {
		return nil, fmt.Errorf("empty opaque config parameters")
	}
	var cfg v1alpha1.VPCAttachmentConfig
	if err := json.Unmarshal(raw.Raw, &cfg); err != nil {
		return nil, fmt.Errorf("unmarshal VPCAttachmentConfig: %w", err)
	}
	return &cfg, nil
}

// MergeConfig overlays non-empty fields from override onto base.
func MergeConfig(base, override v1alpha1.VPCAttachmentConfig) v1alpha1.VPCAttachmentConfig {
	out := base
	if override.Subnetwork != "" {
		out.Subnetwork = override.Subnetwork
	}
	if override.AliasPrefixLength != 0 {
		out.AliasPrefixLength = override.AliasPrefixLength
	}
	if override.SubnetworkRangeName != "" {
		out.SubnetworkRangeName = override.SubnetworkRangeName
	}
	if override.ParentNIC != "" {
		out.ParentNIC = override.ParentNIC
	}
	if override.InterfaceName != "" {
		out.InterfaceName = override.InterfaceName
	}
	if override.IPVLanMode != "" {
		out.IPVLanMode = override.IPVLanMode
	}
	if override.IdleTimeoutSeconds != nil {
		v := *override.IdleTimeoutSeconds
		out.IdleTimeoutSeconds = &v
	}
	if len(override.Routes) > 0 {
		out.Routes = append([]v1alpha1.RouteSpec(nil), override.Routes...)
	}
	return out
}

// ResolveClaimConfigs extracts all vpc-span.gke.io request configurations from a ResourceClaim
// by combining DeviceClass opaque parameters with any Claim-level opaque overrides.
func ResolveClaimConfigs(claim *resourcev1.ResourceClaim, classes map[string]*resourcev1.DeviceClass) ([]ClaimRequestConfig, error) {
	var results []ClaimRequestConfig
	for _, req := range claim.Spec.Devices.Requests {
		if req.Exactly == nil {
			continue
		}
		dcName := req.Exactly.DeviceClassName
		dc, ok := classes[dcName]
		if !ok || dc == nil {
			continue
		}

		var merged v1alpha1.VPCAttachmentConfig
		matchedDriver := false

		for _, cfg := range dc.Spec.Config {
			if cfg.Opaque == nil || cfg.Opaque.Driver != v1alpha1.DriverName {
				continue
			}
			parsed, err := DecodeVPCAttachmentConfig(cfg.Opaque.Parameters)
			if err != nil {
				return nil, fmt.Errorf("deviceClass %q config: %w", dcName, err)
			}
			merged = MergeConfig(merged, *parsed)
			matchedDriver = true
		}

		for _, cfg := range claim.Spec.Devices.Config {
			if cfg.Opaque == nil || cfg.Opaque.Driver != v1alpha1.DriverName {
				continue
			}
			if len(cfg.Requests) > 0 && !slices.Contains(cfg.Requests, req.Name) {
				continue
			}
			parsed, err := DecodeVPCAttachmentConfig(cfg.Opaque.Parameters)
			if err != nil {
				return nil, fmt.Errorf("claim %s/%s config: %w", claim.Namespace, claim.Name, err)
			}
			merged = MergeConfig(merged, *parsed)
			matchedDriver = true
		}

		if !matchedDriver {
			continue
		}

		merged.ApplyDefaults()
		subRef, err := ipam.ParseSubnetwork(merged.Subnetwork)
		if err != nil {
			return nil, fmt.Errorf("claim %s/%s request %q: %w", claim.Namespace, claim.Name, req.Name, err)
		}
		merged.Subnetwork = subRef.Canonical

		results = append(results, ClaimRequestConfig{
			RequestName:   req.Name,
			DeviceClass:   dcName,
			Config:        merged,
			SubnetworkRef: subRef,
		})
	}
	return results, nil
}

// ResolveAllocatedConfig extracts the merged VPCAttachmentConfig for a specific request
// from an allocated ResourceClaim's Status.Allocation.Devices.Config.
func ResolveAllocatedConfig(claim *resourcev1.ResourceClaim, requestName string) (v1alpha1.VPCAttachmentConfig, error) {
	var merged v1alpha1.VPCAttachmentConfig
	if claim.Status.Allocation == nil {
		return merged, fmt.Errorf("claim %s/%s is not allocated", claim.Namespace, claim.Name)
	}
	for _, cfg := range claim.Status.Allocation.Devices.Config {
		if cfg.Opaque == nil || cfg.Opaque.Driver != v1alpha1.DriverName {
			continue
		}
		if len(cfg.Requests) > 0 && !slices.Contains(cfg.Requests, requestName) {
			continue
		}
		parsed, err := DecodeVPCAttachmentConfig(cfg.Opaque.Parameters)
		if err != nil {
			return merged, err
		}
		merged = MergeConfig(merged, *parsed)
	}
	merged.ApplyDefaults()
	return merged, nil
}
