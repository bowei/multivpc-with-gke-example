//go:build linux

package netns

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
	vishnetns "github.com/vishvananda/netns"
)

// LinuxPlumber implements Plumber using Linux netlink and network namespaces.
type LinuxPlumber struct{}

// NewPlumber returns a Linux netlink Plumber.
func NewPlumber() Plumber {
	return &LinuxPlumber{}
}

// EnsureHostVLAN idempotently creates and brings UP the host-side 802.1Q VLAN link
// <parent>.<vlanID> anchored to the GCE parent vNIC.
func (p *LinuxPlumber) EnsureHostVLAN(spec HostVLANSpec) (string, error) {
	parent, err := findParentLink(spec.ParentNIC, spec.ParentMAC)
	if err != nil {
		return "", err
	}
	vlanName := fmt.Sprintf("%s.%d", parent.Attrs().Name, spec.VLANID)

	link, err := netlink.LinkByName(vlanName)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return "", fmt.Errorf("lookup VLAN link %s: %w", vlanName, err)
		}
		vlan := &netlink.Vlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:        vlanName,
				ParentIndex: parent.Attrs().Index,
			},
			VlanId: int(spec.VLANID),
		}
		if err := netlink.LinkAdd(vlan); err != nil && !errors.Is(err, syscall.EEXIST) {
			return "", fmt.Errorf("create VLAN link %s on %s: %w", vlanName, parent.Attrs().Name, err)
		}
		link, err = netlink.LinkByName(vlanName)
		if err != nil {
			return "", fmt.Errorf("re-fetch VLAN link %s: %w", vlanName, err)
		}
	}

	if spec.VLANMAC != "" {
		hwAddr, err := net.ParseMAC(spec.VLANMAC)
		if err != nil {
			return "", fmt.Errorf("parse VLAN MAC %q: %w", spec.VLANMAC, err)
		}
		if !strings.EqualFold(link.Attrs().HardwareAddr.String(), hwAddr.String()) {
			if err := netlink.LinkSetHardwareAddr(link, hwAddr); err != nil {
				return "", fmt.Errorf("set MAC %s on %s: %w", hwAddr, vlanName, err)
			}
		}
	}

	if spec.MTU > 0 && link.Attrs().MTU != int(spec.MTU) {
		if err := netlink.LinkSetMTU(link, int(spec.MTU)); err != nil {
			return "", fmt.Errorf("set MTU %d on %s: %w", spec.MTU, vlanName, err)
		}
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return "", fmt.Errorf("bring up VLAN link %s: %w", vlanName, err)
	}
	return vlanName, nil
}

// DeleteHostVLAN deletes the host-side 802.1Q VLAN link if it exists.
func (p *LinuxPlumber) DeleteHostVLAN(parentNIC, parentMAC string, vlanID int64) error {
	parent, err := findParentLink(parentNIC, parentMAC)
	if err != nil {
		return nil
	}
	vlanName := fmt.Sprintf("%s.%d", parent.Attrs().Name, vlanID)
	link, err := netlink.LinkByName(vlanName)
	if err != nil {
		return nil
	}
	return netlink.LinkDel(link)
}

// AttachPodInterface creates an ipvlan child on the host VLAN link, moves it into netnsPath,
// renames it to spec.InterfaceName, assigns the Alias IP, and configures policy & explicit routes.
func (p *LinuxPlumber) AttachPodInterface(netnsPath string, spec PodInterfaceSpec) error {
	if netnsPath == "" {
		return fmt.Errorf("empty pod netns path")
	}
	vlanName, err := p.EnsureHostVLAN(spec.HostVLANSpec)
	if err != nil {
		return err
	}
	vlanLink, err := netlink.LinkByName(vlanName)
	if err != nil {
		return fmt.Errorf("lookup host VLAN link %s: %w", vlanName, err)
	}

	tmpName := randomTmpLinkName()
	ipvl := &netlink.IPVlan{
		LinkAttrs: netlink.LinkAttrs{
			Name:        tmpName,
			ParentIndex: vlanLink.Attrs().Index,
		},
		Mode: parseIPVLanMode(spec.IPVLanMode),
		Flag: netlink.IPVLAN_FLAG_BRIDGE,
	}
	if err := netlink.LinkAdd(ipvl); err != nil {
		return fmt.Errorf("create ipvlan %s on %s: %w", tmpName, vlanName, err)
	}
	child, err := netlink.LinkByName(tmpName)
	if err != nil {
		return fmt.Errorf("lookup created ipvlan %s: %w", tmpName, err)
	}

	targetNS, err := vishnetns.GetFromPath(netnsPath)
	if err != nil {
		_ = netlink.LinkDel(child)
		return fmt.Errorf("open pod netns %s: %w", netnsPath, err)
	}
	defer targetNS.Close()

	if err := netlink.LinkSetNsFd(child, int(targetNS)); err != nil {
		_ = netlink.LinkDel(child)
		return fmt.Errorf("move ipvlan %s to netns %s: %w", tmpName, netnsPath, err)
	}

	// Switch OS thread into Pod netns to configure link name, IP, MTU, and routes.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := vishnetns.Get()
	if err != nil {
		return fmt.Errorf("get host netns: %w", err)
	}
	defer origNS.Close()

	if err := vishnetns.Set(targetNS); err != nil {
		return fmt.Errorf("enter pod netns %s: %w", netnsPath, err)
	}
	defer func() {
		_ = vishnetns.Set(origNS)
	}()

	return configurePodLink(tmpName, spec)
}

func configurePodLink(tmpName string, spec PodInterfaceSpec) error {
	link, err := netlink.LinkByName(tmpName)
	if err != nil {
		return fmt.Errorf("find moved link %s in pod netns: %w", tmpName, err)
	}

	ifName := spec.InterfaceName
	if ifName == "" {
		ifName = "net1"
	}
	if err := netlink.LinkSetName(link, ifName); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpName, ifName, err)
	}
	link, err = netlink.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("re-fetch renamed link %s: %w", ifName, err)
	}

	if spec.MTU > 0 {
		if err := netlink.LinkSetMTU(link, int(spec.MTU)); err != nil {
			return fmt.Errorf("set MTU %d on %s: %w", spec.MTU, ifName, err)
		}
	}

	prefixLen := spec.PrefixLen
	if prefixLen <= 0 || prefixLen > 32 {
		prefixLen = 32
	}
	podIP := net.ParseIP(spec.IP)
	if podIP == nil || podIP.To4() == nil {
		return fmt.Errorf("invalid IPv4 address %q", spec.IP)
	}

	ipNet := &net.IPNet{
		IP:   podIP.To4(),
		Mask: net.CIDRMask(prefixLen, 32),
	}
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: ipNet}); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("assign %s to %s: %w", ipNet, ifName, err)
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring up %s: %w", ifName, err)
	}

	gwIP := net.ParseIP(spec.GatewayIP)
	if gwIP != nil && gwIP.To4() != nil {
		gwIP = gwIP.To4()
		// Ensure on-link host route to gateway when using /32 or non-local gateway mask.
		if !ipNet.Contains(gwIP) {
			gwHostNet := &net.IPNet{IP: gwIP, Mask: net.CIDRMask(32, 32)}
			_ = netlink.RouteReplace(&netlink.Route{
				LinkIndex: link.Attrs().Index,
				Dst:       gwHostNet,
				Scope:     netlink.SCOPE_LINK,
			})
		}

		// Policy-based routing table (1000 + vlanID) so replies sourced from this Alias IP
		// egress via this dynamic NIC rather than eth0's default route.
		tableID := int(1000 + spec.VLANID)
		if !ipNet.Contains(gwIP) {
			gwHostNet := &net.IPNet{IP: gwIP, Mask: net.CIDRMask(32, 32)}
			_ = netlink.RouteReplace(&netlink.Route{
				LinkIndex: link.Attrs().Index,
				Dst:       gwHostNet,
				Scope:     netlink.SCOPE_LINK,
				Table:     tableID,
			})
		}
		if err := netlink.RouteReplace(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Gw:        gwIP,
			Table:     tableID,
		}); err != nil {
			return fmt.Errorf("add default route in policy table %d via %s: %w", tableID, gwIP, err)
		}

		rule := netlink.NewRule()
		rule.Src = &net.IPNet{IP: podIP.To4(), Mask: net.CIDRMask(32, 32)}
		rule.Table = tableID
		rule.Priority = tableID
		if err := netlink.RuleAdd(rule); err != nil && !errors.Is(err, syscall.EEXIST) {
			return fmt.Errorf("add ip rule from %s lookup %d: %w", podIP, tableID, err)
		}
	}

	// Install explicit static routes requested in VPCAttachmentConfig.
	for _, r := range spec.Routes {
		_, dstNet, err := net.ParseCIDR(r.Dst)
		if err != nil {
			return fmt.Errorf("parse route dst %q: %w", r.Dst, err)
		}
		routeGw := gwIP
		if r.Gw != "" {
			routeGw = net.ParseIP(r.Gw)
		}
		if err := netlink.RouteReplace(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Dst:       dstNet,
			Gw:        routeGw,
		}); err != nil {
			return fmt.Errorf("add static route %s via %s: %w", r.Dst, routeGw, err)
		}
	}

	return nil
}

func findParentLink(parentNIC, parentMAC string) (netlink.Link, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("list host links: %w", err)
	}
	if parentMAC != "" {
		for _, l := range links {
			if l.Type() == "vlan" || l.Type() == "ipvlan" {
				continue
			}
			if strings.EqualFold(l.Attrs().HardwareAddr.String(), parentMAC) {
				return l, nil
			}
		}
	}
	// Fallback to common GCE OS interface names if MAC was not supplied.
	var candidates []string
	if parentNIC != "" {
		candidates = append(candidates, parentNIC)
	}
	switch parentNIC {
	case "nic1":
		candidates = append(candidates, "eth1", "ens5")
	case "nic2":
		candidates = append(candidates, "eth2", "ens6")
	default:
		candidates = append(candidates, "eth0", "ens4", "ens3")
	}
	for _, candidate := range candidates {
		if l, err := netlink.LinkByName(candidate); err == nil {
			return l, nil
		}
	}
	return nil, fmt.Errorf("could not locate host parent link for %q (MAC %q)", parentNIC, parentMAC)
}

func parseIPVLanMode(mode string) netlink.IPVlanMode {
	switch strings.ToLower(mode) {
	case "l3":
		return netlink.IPVLAN_MODE_L3
	case "l3s":
		return netlink.IPVLAN_MODE_L3S
	default:
		return netlink.IPVLAN_MODE_L2
	}
}

func randomTmpLinkName() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "vspan" + hex.EncodeToString(b[:])
}
