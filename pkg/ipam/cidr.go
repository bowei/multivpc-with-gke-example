package ipam

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

var (
	subnetworkRe = regexp.MustCompile(`(?:https://www\.googleapis\.com/compute/[^/]+/)?projects/([^/]+)/regions/([^/]+)/subnetworks/([^/]+)$`)
	networkRe    = regexp.MustCompile(`(?:https://www\.googleapis\.com/compute/[^/]+/)?projects/([^/]+)/global/networks/([^/]+)$`)
	providerIDRe = regexp.MustCompile(`^gce://([^/]+)/([^/]+)/([^/]+)$`)
	deviceNameRe = regexp.MustCompile(`^([a-z0-9]+)-v([0-9]+)-([0-9]+-[0-9]+-[0-9]+-[0-9]+)$`)
)

// SubnetworkRef holds parsed GCE subnetwork coordinates.
type SubnetworkRef struct {
	Project   string
	Region    string
	Name      string
	Canonical string
}

// ParseSubnetwork parses a GCE subnetwork resource path or full self-link URL.
func ParseSubnetwork(raw string) (SubnetworkRef, error) {
	trimmed := strings.TrimSpace(raw)
	m := subnetworkRe.FindStringSubmatch(trimmed)
	if len(m) != 4 {
		return SubnetworkRef{}, fmt.Errorf("invalid GCE subnetwork %q: expected projects/<project>/regions/<region>/subnetworks/<name>", raw)
	}
	return SubnetworkRef{
		Project:   m[1],
		Region:    m[2],
		Name:      m[3],
		Canonical: fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", m[1], m[2], m[3]),
	}, nil
}

// ParseNetworkName extracts the short VPC network name from a GCE network URL or path.
func ParseNetworkName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	m := networkRe.FindStringSubmatch(trimmed)
	if len(m) == 3 {
		return m[2]
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return trimmed[idx+1:]
	}
	return trimmed
}

// InstanceRef holds parsed GCE instance coordinates from node.spec.providerID.
type InstanceRef struct {
	Project string
	Zone    string
	Name    string
}

// ParseProviderID parses a Kubernetes GCE providerID ("gce://<project>/<zone>/<instance>").
func ParseProviderID(providerID string) (InstanceRef, error) {
	m := providerIDRe.FindStringSubmatch(strings.TrimSpace(providerID))
	if len(m) != 4 {
		return InstanceRef{}, fmt.Errorf("invalid GCE providerID %q: expected gce://<project>/<zone>/<instance>", providerID)
	}
	return InstanceRef{
		Project: m[1],
		Zone:    m[2],
		Name:    m[3],
	}, nil
}

// AttachmentName generates a deterministic, DNS-1123-safe name (<= 63 chars) for a (node, subnetwork) pair.
func AttachmentName(nodeName, canonicalSubnetwork string) string {
	h := sha256.Sum256([]byte(nodeName + "|" + canonicalSubnetwork))
	shortHash := hex.EncodeToString(h[:6]) // 12 hex chars

	safeNode := sanitizeDNSLabel(nodeName)
	maxPrefix := 63 - len(shortHash) - 6 // len("dnic-") + len("-") + len(shortHash)
	if len(safeNode) > maxPrefix {
		safeNode = strings.TrimRight(safeNode[:maxPrefix], "-")
	}
	if safeNode == "" {
		safeNode = "node"
	}
	return fmt.Sprintf("dnic-%s-%s", safeNode, shortHash)
}

func sanitizeDNSLabel(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ExpandCIDRs expands one or more IPv4 CIDR blocks (or bare IPs) into individual IPv4 addresses.
// In GCP Alias IP ranges, all addresses in an assigned alias CIDR (including .0 and .255 when
// inside a larger subnet) are routable host IPs.
func ExpandCIDRs(cidrs []string) ([]string, error) {
	var ips []string
	seen := make(map[netip.Addr]struct{})
	for _, raw := range cidrs {
		var prefix netip.Prefix
		if strings.Contains(raw, "/") {
			p, err := netip.ParsePrefix(strings.TrimSpace(raw))
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", raw, err)
			}
			prefix = p.Masked()
		} else {
			addr, err := netip.ParseAddr(strings.TrimSpace(raw))
			if err != nil {
				return nil, fmt.Errorf("invalid IP %q: %w", raw, err)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if !prefix.Addr().Is4() {
			return nil, fmt.Errorf("only IPv4 alias CIDRs are supported, got %q", raw)
		}
		// Guard against accidentally expanding enormous CIDRs in ResourceSlices.
		if prefix.Bits() < 20 {
			return nil, fmt.Errorf("alias CIDR %q is too large (minimum prefix length /20)", raw)
		}
		for addr := prefix.Addr(); prefix.Contains(addr); addr = addr.Next() {
			if _, ok := seen[addr]; !ok {
				seen[addr] = struct{}{}
				ips = append(ips, addr.String())
			}
		}
	}
	return ips, nil
}

// DeviceName formats a deterministic DNS-label DRA device name for an Alias IP slot.
// Example: ("nic0", 42, "10.20.0.32") -> "nic0-v42-10-20-0-32" (always <= 63 chars).
func DeviceName(parentNIC string, vlanID int64, ip string) string {
	return fmt.Sprintf("%s-v%d-%s", sanitizeDNSLabel(parentNIC), vlanID, strings.ReplaceAll(ip, ".", "-"))
}

// ParsedDevice holds fields extracted from a DRA device name produced by DeviceName.
type ParsedDevice struct {
	ParentNIC string
	VLANID    int64
	IP        string
}

// ParseDeviceName parses a DRA device name generated by DeviceName.
func ParseDeviceName(name string) (ParsedDevice, error) {
	m := deviceNameRe.FindStringSubmatch(name)
	if len(m) != 4 {
		return ParsedDevice{}, fmt.Errorf("unrecognized device name %q", name)
	}
	vlan, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return ParsedDevice{}, fmt.Errorf("invalid VLAN in device name %q: %w", name, err)
	}
	ipStr := strings.ReplaceAll(m[3], "-", ".")
	addr, err := netip.ParseAddr(ipStr)
	if err != nil || !addr.Is4() {
		return ParsedDevice{}, fmt.Errorf("invalid IPv4 in device name %q", name)
	}
	return ParsedDevice{
		ParentNIC: m[1],
		VLANID:    vlan,
		IP:        addr.String(),
	}, nil
}
