package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// DriverName is the Kubernetes DRA driver name for gke-vm-vpc-span.
	DriverName = "vpc-span.gke.io"

	// FinalizerName protects DynamicNICAttachment objects until the GCE dynamic NIC is deleted.
	FinalizerName = "vpc-span.gke.io/finalizer"

	// DefaultParentNIC is the default GCE parent vNIC for dynamic NIC VLAN subinterfaces.
	DefaultParentNIC = "nic0"

	// DefaultAliasPrefixLength allocates a /27 (32 Alias IPs) per attached Node by default.
	DefaultAliasPrefixLength = 27

	// DefaultInterfaceName is the default network interface name created inside the Pod netns.
	DefaultInterfaceName = "net1"

	// DefaultIPVLanMode is the default Linux ipvlan mode.
	DefaultIPVLanMode = "l2"

	// DefaultIdleTimeoutSeconds is the default grace period before draining an unused DynamicNICAttachment.
	DefaultIdleTimeoutSeconds = 120

	// MinVLANID and MaxVLANID are GCP's allowed 802.1Q VLAN ID bounds for Dynamic NICs.
	MinVLANID = 2
	MaxVLANID = 255
)

// DRA ResourceSlice attribute keys (each StringValue is guaranteed <= 64 chars).
const (
	AttrProject    = "project"
	AttrRegion     = "region"
	AttrSubnetwork = "subnetwork"
	AttrNetwork    = "network"
	AttrIP         = "ip"
	AttrVLAN       = "vlan"
	AttrParentNIC  = "parentNIC"
	AttrAttachment = "attachment"
)

// AttachmentPhase represents the lifecycle state of a DynamicNICAttachment.
type AttachmentPhase string

const (
	PhasePending   AttachmentPhase = "Pending"
	PhaseAttaching AttachmentPhase = "Attaching"
	PhaseReady     AttachmentPhase = "Ready"
	PhaseDraining  AttachmentPhase = "Draining"
	PhaseDetaching AttachmentPhase = "Detaching"
	PhaseFailed    AttachmentPhase = "Failed"
)

// RouteSpec defines an additional static route installed in the Pod network namespace.
type RouteSpec struct {
	// Dst is the destination CIDR (e.g. "10.200.0.0/16").
	Dst string `json:"dst"`
	// Gw is an optional next-hop IP; if empty, the dynamic NIC's subnet gateway is used.
	Gw string `json:"gw,omitempty"`
}

// VPCAttachmentConfig is the opaque DRA parameter object embedded in a DeviceClass or ResourceClaim.
type VPCAttachmentConfig struct {
	metav1.TypeMeta `json:",inline"`

	// Subnetwork is the target GCP subnetwork resource path
	// (e.g. "projects/proj-b/regions/us-central1/subnetworks/subnet-1").
	Subnetwork string `json:"subnetwork"`

	// AliasPrefixLength is the IPv4 CIDR prefix length for the Alias IP block requested
	// per Node (e.g. 27 for /27 = 32 IPs). Defaults to 27.
	AliasPrefixLength int32 `json:"aliasPrefixLength,omitempty"`

	// SubnetworkRangeName optionally selects a secondary IP range on the target subnetwork.
	// Empty means the subnetwork's primary IP range.
	SubnetworkRangeName string `json:"subnetworkRangeName,omitempty"`

	// ParentNIC is the parent vNIC on the GKE node VM. Defaults to "nic0".
	ParentNIC string `json:"parentNIC,omitempty"`

	// InterfaceName is the desired interface name inside the Pod network namespace. Defaults to "net1".
	InterfaceName string `json:"interfaceName,omitempty"`

	// IPVLanMode selects the Linux ipvlan mode: "l2", "l3", or "l3s". Defaults to "l2".
	IPVLanMode string `json:"ipvlanMode,omitempty"`

	// IdleTimeoutSeconds controls how long an unused DynamicNICAttachment waits before draining.
	IdleTimeoutSeconds *int32 `json:"idleTimeoutSeconds,omitempty"`

	// Routes defines extra destination CIDRs routed over the dynamic NIC inside the Pod netns.
	Routes []RouteSpec `json:"routes,omitempty"`
}

// ApplyDefaults fills unset fields on VPCAttachmentConfig with defaults.
// ParentNIC is intentionally left empty if unspecified so the provisioner can
// auto-select nic0 vs secondary parent NIC (e.g. nic1 on Dataplane V2).
func (c *VPCAttachmentConfig) ApplyDefaults() {
	if c.AliasPrefixLength == 0 {
		c.AliasPrefixLength = DefaultAliasPrefixLength
	}
	if c.InterfaceName == "" {
		c.InterfaceName = DefaultInterfaceName
	}
	if c.IPVLanMode == "" {
		c.IPVLanMode = DefaultIPVLanMode
	}
	if c.IdleTimeoutSeconds == nil {
		d := int32(DefaultIdleTimeoutSeconds)
		c.IdleTimeoutSeconds = &d
	}
}

// DeepCopyInto copies the receiver into out.
func (in *VPCAttachmentConfig) DeepCopyInto(out *VPCAttachmentConfig) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	if in.IdleTimeoutSeconds != nil {
		v := *in.IdleTimeoutSeconds
		out.IdleTimeoutSeconds = &v
	}
	if in.Routes != nil {
		out.Routes = make([]RouteSpec, len(in.Routes))
		copy(out.Routes, in.Routes)
	}
}

// DeepCopy creates a deep copy of VPCAttachmentConfig.
func (in *VPCAttachmentConfig) DeepCopy() *VPCAttachmentConfig {
	if in == nil {
		return nil
	}
	out := new(VPCAttachmentConfig)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *VPCAttachmentConfig) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DynamicNICAttachmentSpec defines the desired state of a GCE Dynamic NIC on a Node.
type DynamicNICAttachmentSpec struct {
	NodeName            string `json:"nodeName"`
	Project             string `json:"project"`
	Zone                string `json:"zone"`
	InstanceName        string `json:"instanceName"`
	ParentNIC           string `json:"parentNIC"`
	VLANID              int64  `json:"vlanID"`
	Subnetwork          string `json:"subnetwork"`
	AliasPrefixLength   int32  `json:"aliasPrefixLength,omitempty"`
	SubnetworkRangeName string `json:"subnetworkRangeName,omitempty"`
	IdleTimeoutSeconds  int32  `json:"idleTimeoutSeconds,omitempty"`
}

// DynamicNICAttachmentStatus captures the observed state of the GCE Dynamic NIC and its Alias IPs.
type DynamicNICAttachmentStatus struct {
	Phase                AttachmentPhase    `json:"phase,omitempty"`
	NetworkInterfaceName string             `json:"networkInterfaceName,omitempty"`
	Network              string             `json:"network,omitempty"`
	MACAddress           string             `json:"macAddress,omitempty"`
	PrimaryIP            string             `json:"primaryIP,omitempty"`
	GatewayIP            string             `json:"gatewayIP,omitempty"`
	MTU                  int32              `json:"mtu,omitempty"`
	AliasCIDRs           []string           `json:"aliasCIDRs,omitempty"`
	TotalIPs             int32              `json:"totalIPs,omitempty"`
	AllocatedClaims      int32              `json:"allocatedClaims,omitempty"`
	LastUsedTime         *metav1.Time       `json:"lastUsedTime,omitempty"`
	Message              string             `json:"message,omitempty"`
	Conditions           []metav1.Condition `json:"conditions,omitempty"`
}

// DynamicNICAttachment represents one GCP Dynamic NIC + Alias IP block attached to one Node
// for a specific target VPC subnetwork.
type DynamicNICAttachment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DynamicNICAttachmentSpec   `json:"spec,omitempty"`
	Status DynamicNICAttachmentStatus `json:"status,omitempty"`
}

// DynamicNICAttachmentList contains a list of DynamicNICAttachment resources.
type DynamicNICAttachmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DynamicNICAttachment `json:"items"`
}

// DeepCopyInto copies DynamicNICAttachmentSpec.
func (in *DynamicNICAttachmentSpec) DeepCopyInto(out *DynamicNICAttachmentSpec) {
	*out = *in
}

// DeepCopyInto copies DynamicNICAttachmentStatus.
func (in *DynamicNICAttachmentStatus) DeepCopyInto(out *DynamicNICAttachmentStatus) {
	*out = *in
	if in.AliasCIDRs != nil {
		out.AliasCIDRs = make([]string, len(in.AliasCIDRs))
		copy(out.AliasCIDRs, in.AliasCIDRs)
	}
	if in.LastUsedTime != nil {
		out.LastUsedTime = in.LastUsedTime.DeepCopy()
	}
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

// DeepCopyInto copies DynamicNICAttachment.
func (in *DynamicNICAttachment) DeepCopyInto(out *DynamicNICAttachment) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a deep copy of DynamicNICAttachment.
func (in *DynamicNICAttachment) DeepCopy() *DynamicNICAttachment {
	if in == nil {
		return nil
	}
	out := new(DynamicNICAttachment)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *DynamicNICAttachment) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies DynamicNICAttachmentList.
func (in *DynamicNICAttachmentList) DeepCopyInto(out *DynamicNICAttachmentList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]DynamicNICAttachment, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy creates a deep copy of DynamicNICAttachmentList.
func (in *DynamicNICAttachmentList) DeepCopy() *DynamicNICAttachmentList {
	if in == nil {
		return nil
	}
	out := new(DynamicNICAttachmentList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *DynamicNICAttachmentList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
