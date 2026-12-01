package controller

import (
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/ipam"
)

// CandidateResult describes a selected Node and free VLAN ID for a new DynamicNICAttachment.
type CandidateResult struct {
	Node     *corev1.Node
	Instance ipam.InstanceRef
	VLANID   int64
}

// MissingAttachment pairs a missing canonical subnetwork with an allocated VLAN ID on the chosen Node.
type MissingAttachment struct {
	Subnetwork string
	VLANID     int64
}

// ColocationPlan specifies a single Node and the missing DynamicNICAttachments needed so that
// a Pod requiring one or more subnetworks can co-locate all of its VPC attachments on that Node.
type ColocationPlan struct {
	Node     *corev1.Node
	Instance ipam.InstanceRef
	Missing  []MissingAttachment
}

// HasColocatedCapacity returns true if at least one eligible Node currently has available
// (or in-flight Pending/Attaching) capacity for ALL canonical subnetworks in requiredSubnetworks.
func HasColocatedCapacity(
	nodes []corev1.Node,
	attachments []v1alpha1.DynamicNICAttachment,
	pod *corev1.Pod,
	requiredSubnetworks []string,
) bool {
	if len(requiredSubnetworks) == 0 {
		return true
	}
	byNode := indexAttachmentsByNode(attachments)

	for i := range nodes {
		node := &nodes[i]
		if !isNodeEligibleForPod(node, pod) {
			continue
		}
		nodeAtts := byNode[node.Name]
		allSatisfied := true
		for _, sub := range requiredSubnetworks {
			att := nodeAtts[sub]
			if att == nil || !attachmentHasCapacityOrPending(att) {
				allSatisfied = false
				break
			}
		}
		if allSatisfied {
			return true
		}
	}
	return false
}

// SelectColocationCandidate chooses a single eligible GCE Node that can satisfy all
// requiredSubnetworks, preferring Nodes that already have the most required subnetworks ready
// and returning only the missing attachments to create on that Node.
func SelectColocationCandidate(
	nodes []corev1.Node,
	attachments []v1alpha1.DynamicNICAttachment,
	pod *corev1.Pod,
	requiredSubnetworks []string,
	parentNIC string,
	maxDynamicNICsPerNode int,
) (*ColocationPlan, error) {
	if parentNIC == "" {
		parentNIC = v1alpha1.DefaultParentNIC
	}
	if maxDynamicNICsPerNode <= 0 {
		maxDynamicNICsPerNode = 10
	}

	type nodeUsage struct {
		totalNICs int
		bySubnet  map[string]*v1alpha1.DynamicNICAttachment
		usedVLANs map[int64]bool
	}
	usageByNode := make(map[string]*nodeUsage, len(nodes))
	for i := range attachments {
		att := &attachments[i]
		u := usageByNode[att.Spec.NodeName]
		if u == nil {
			u = &nodeUsage{
				bySubnet:  make(map[string]*v1alpha1.DynamicNICAttachment),
				usedVLANs: make(map[int64]bool),
			}
			usageByNode[att.Spec.NodeName] = u
		}
		u.totalNICs++
		if att.Spec.ParentNIC == parentNIC || (att.Spec.ParentNIC == "" && parentNIC == v1alpha1.DefaultParentNIC) {
			u.usedVLANs[att.Spec.VLANID] = true
		}
		if subRef, err := ipam.ParseSubnetwork(att.Spec.Subnetwork); err == nil {
			u.bySubnet[subRef.Canonical] = att
		}
	}

	type scored struct {
		node         *corev1.Node
		instance     ipam.InstanceRef
		missingCount int
		nicCount     int
		missing      []MissingAttachment
	}
	var candidates []scored

	for i := range nodes {
		node := &nodes[i]
		if !isNodeEligibleForPod(node, pod) {
			continue
		}
		inst, err := ipam.ParseProviderID(node.Spec.ProviderID)
		if err != nil {
			continue
		}

		u := usageByNode[node.Name]
		nicCount := 0
		usedCopy := make(map[int64]bool)
		if u != nil {
			nicCount = u.totalNICs
			for v := range u.usedVLANs {
				usedCopy[v] = true
			}
		}

		var missing []MissingAttachment
		feasible := true
		for _, sub := range requiredSubnetworks {
			var existing *v1alpha1.DynamicNICAttachment
			if u != nil {
				existing = u.bySubnet[sub]
			}
			if existing != nil {
				if attachmentHasCapacityOrPending(existing) {
					continue
				}
				// Existing attachment for this subnetwork is full, draining, or failed:
				// GCP forbids attaching a second NIC for the same subnetwork on this VM.
				feasible = false
				break
			}
			vlanID, ok := allocateVLAN(usedCopy)
			if !ok {
				feasible = false
				break
			}
			usedCopy[vlanID] = true
			missing = append(missing, MissingAttachment{Subnetwork: sub, VLANID: vlanID})
		}

		if !feasible || nicCount+len(missing) > maxDynamicNICsPerNode {
			continue
		}
		candidates = append(candidates, scored{
			node:         node,
			instance:     inst,
			missingCount: len(missing),
			nicCount:     nicCount,
			missing:      missing,
		})
	}

	if len(candidates) == 0 {
		return nil, fmt.Errorf("no eligible GKE node available to co-locate subnetworks %v", requiredSubnetworks)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].missingCount != candidates[j].missingCount {
			return candidates[i].missingCount < candidates[j].missingCount
		}
		if candidates[i].nicCount != candidates[j].nicCount {
			return candidates[i].nicCount < candidates[j].nicCount
		}
		return candidates[i].node.Name < candidates[j].node.Name
	})

	best := candidates[0]
	return &ColocationPlan{
		Node:     best.node,
		Instance: best.instance,
		Missing:  best.missing,
	}, nil
}

func indexAttachmentsByNode(attachments []v1alpha1.DynamicNICAttachment) map[string]map[string]*v1alpha1.DynamicNICAttachment {
	out := make(map[string]map[string]*v1alpha1.DynamicNICAttachment)
	for i := range attachments {
		att := &attachments[i]
		if att.DeletionTimestamp != nil {
			continue
		}
		subRef, err := ipam.ParseSubnetwork(att.Spec.Subnetwork)
		if err != nil {
			continue
		}
		if out[att.Spec.NodeName] == nil {
			out[att.Spec.NodeName] = make(map[string]*v1alpha1.DynamicNICAttachment)
		}
		out[att.Spec.NodeName][subRef.Canonical] = att
	}
	return out
}

func attachmentHasCapacityOrPending(att *v1alpha1.DynamicNICAttachment) bool {
	if att == nil || att.DeletionTimestamp != nil {
		return false
	}
	switch att.Status.Phase {
	case "", v1alpha1.PhasePending, v1alpha1.PhaseAttaching:
		return true
	case v1alpha1.PhaseReady:
		return att.Status.TotalIPs > att.Status.AllocatedClaims
	default:
		return false
	}
}

// HasAvailableCapacity checks whether any existing non-draining DynamicNICAttachment for
// canonicalSubnetwork on an eligible Node has unused Alias IP capacity (or is currently attaching).
func HasAvailableCapacity(
	nodes []corev1.Node,
	attachments []v1alpha1.DynamicNICAttachment,
	pod *corev1.Pod,
	canonicalSubnetwork string,
) bool {
	nodeMap := make(map[string]*corev1.Node, len(nodes))
	for i := range nodes {
		nodeMap[nodes[i].Name] = &nodes[i]
	}

	for i := range attachments {
		att := &attachments[i]
		if att.DeletionTimestamp != nil {
			continue
		}
		subRef, err := ipam.ParseSubnetwork(att.Spec.Subnetwork)
		if err != nil || subRef.Canonical != canonicalSubnetwork {
			continue
		}
		node := nodeMap[att.Spec.NodeName]
		if node == nil || !isNodeEligibleForPod(node, pod) {
			continue
		}
		switch att.Status.Phase {
		case "", v1alpha1.PhasePending, v1alpha1.PhaseAttaching:
			// An attachment is already in progress on an eligible Node; wait for it to finish.
			return true
		case v1alpha1.PhaseReady:
			if att.Status.TotalIPs > att.Status.AllocatedClaims {
				return true
			}
		}
	}
	return false
}

// SelectCandidateNode chooses an eligible GCE Node that does not already have an attachment
// for canonicalSubnetwork, respects maxDynamicNICsPerNode, and picks the lowest free VLAN ID in [2, 255].
func SelectCandidateNode(
	nodes []corev1.Node,
	attachments []v1alpha1.DynamicNICAttachment,
	pod *corev1.Pod,
	canonicalSubnetwork string,
	parentNIC string,
	maxDynamicNICsPerNode int,
) (*CandidateResult, error) {
	if parentNIC == "" {
		parentNIC = v1alpha1.DefaultParentNIC
	}
	if maxDynamicNICsPerNode <= 0 {
		maxDynamicNICsPerNode = 10
	}

	// Build per-Node attachment inventory.
	type nodeUsage struct {
		totalNICs      int
		hasSubnetwork  bool
		usedVLANs      map[int64]bool
	}
	usageByNode := make(map[string]*nodeUsage, len(nodes))
	for i := range attachments {
		att := &attachments[i]
		u := usageByNode[att.Spec.NodeName]
		if u == nil {
			u = &nodeUsage{usedVLANs: make(map[int64]bool)}
			usageByNode[att.Spec.NodeName] = u
		}
		u.totalNICs++
		if att.Spec.ParentNIC == parentNIC {
			u.usedVLANs[att.Spec.VLANID] = true
		}
		if subRef, err := ipam.ParseSubnetwork(att.Spec.Subnetwork); err == nil && subRef.Canonical == canonicalSubnetwork {
			u.hasSubnetwork = true
		}
	}

	type scoredCandidate struct {
		node     *corev1.Node
		instance ipam.InstanceRef
		nicCount int
		vlanID   int64
	}
	var candidates []scoredCandidate

	for i := range nodes {
		node := &nodes[i]
		if !isNodeEligibleForPod(node, pod) {
			continue
		}
		inst, err := ipam.ParseProviderID(node.Spec.ProviderID)
		if err != nil {
			continue
		}

		u := usageByNode[node.Name]
		if u != nil {
			if u.hasSubnetwork {
				// GCP allows at most one interface per subnetwork on a VM.
				continue
			}
			if u.totalNICs >= maxDynamicNICsPerNode {
				continue
			}
		}

		var used map[int64]bool
		if u != nil {
			used = u.usedVLANs
		}
		vlanID, ok := allocateVLAN(used)
		if !ok {
			continue
		}
		nicCount := 0
		if u != nil {
			nicCount = u.totalNICs
		}
		candidates = append(candidates, scoredCandidate{
			node:     node,
			instance: inst,
			nicCount: nicCount,
			vlanID:   vlanID,
		})
	}

	if len(candidates) == 0 {
		return nil, fmt.Errorf("no eligible GKE node available for subnetwork %s", canonicalSubnetwork)
	}

	// Spread dynamic NICs evenly across eligible nodes, deterministic tie-break by Node name.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].nicCount != candidates[j].nicCount {
			return candidates[i].nicCount < candidates[j].nicCount
		}
		return candidates[i].node.Name < candidates[j].node.Name
	})

	best := candidates[0]
	return &CandidateResult{
		Node:     best.node,
		Instance: best.instance,
		VLANID:   best.vlanID,
	}, nil
}

func allocateVLAN(used map[int64]bool) (int64, bool) {
	for id := int64(v1alpha1.MinVLANID); id <= int64(v1alpha1.MaxVLANID); id++ {
		if !used[id] {
			return id, true
		}
	}
	return 0, false
}

func isNodeEligibleForPod(node *corev1.Node, pod *corev1.Pod) bool {
	if node.Spec.Unschedulable {
		return false
	}
	if !isNodeReady(node) {
		return false
	}
	if pod == nil {
		return true
	}
	if pod.Spec.NodeName != "" && pod.Spec.NodeName != node.Name {
		return false
	}
	for k, v := range pod.Spec.NodeSelector {
		if node.Labels[k] != v {
			return false
		}
	}
	if !toleratesNodeTaints(node.Spec.Taints, pod.Spec.Tolerations) {
		return false
	}
	if !hasBasicResourceHeadroom(node, pod) {
		return false
	}
	return true
}

func isNodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func toleratesNodeTaints(taints []corev1.Taint, tolerations []corev1.Toleration) bool {
	for _, taint := range taints {
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		tolerated := false
		for _, tol := range tolerations {
			if tol.ToleratesTaint(&taint) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return false
		}
	}
	return true
}

func hasBasicResourceHeadroom(node *corev1.Node, pod *corev1.Pod) bool {
	var reqCPU, reqMem resource.Quantity
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
			reqCPU.Add(q)
		}
		if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
			reqMem.Add(q)
		}
	}
	if allocCPU, ok := node.Status.Allocatable[corev1.ResourceCPU]; ok && !reqCPU.IsZero() {
		if allocCPU.Cmp(reqCPU) < 0 {
			return false
		}
	}
	if allocMem, ok := node.Status.Allocatable[corev1.ResourceMemory]; ok && !reqMem.IsZero() {
		if allocMem.Cmp(reqMem) < 0 {
			return false
		}
	}
	return true
}
