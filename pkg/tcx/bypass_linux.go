//go:build linux

package tcx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"github.com/vishvananda/netlink"
	"k8s.io/klog/v2"
)

const (
	vlanMapEntries = 4096

	pinFileMap     = "vlans"
	pinFileIngress = "tcx_ingress"
	pinFileEgress  = "tcx_egress"
)

type attachedInterface struct {
	ifindex     int
	linkName    string
	pinSubdir   string
	pinned      bool
	vlanMap     *ebpf.Map
	prog        *ebpf.Program
	progID      ebpf.ProgramID
	ingressLink link.Link
	egressLink  link.Link
	activeVLANs map[uint32]bool
}

type linuxManager struct {
	mode     string
	pinDir   string
	mu       sync.Mutex
	attached map[int]*attachedInterface // keyed by ifindex
}

// NewManager creates a Linux eBPF TCX VLAN-bypass manager for the given mode (off|auto|on).
// When pinDir is non-empty (e.g. /sys/fs/bpf/vpc-span), the VLAN allowlist map and TCX links
// are pinned in bpffs so node-agent restarts and upgrades are hitless.
func NewManager(mode, pinDir string) (Manager, error) {
	if err := ValidateMode(mode); err != nil {
		return nil, err
	}
	if mode != ModeOff {
		if err := rlimit.RemoveMemlock(); err != nil {
			klog.Warningf("rlimit.RemoveMemlock failed (non-fatal on kernels >= 5.11): %v", err)
		}
	}
	return &linuxManager{
		mode:     mode,
		pinDir:   pinDir,
		attached: make(map[int]*attachedInterface),
	}, nil
}

func (m *linuxManager) Sync(sets []ParentVLANSet) error {
	if m.mode == ModeOff {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	desiredByIfindex := make(map[int]map[uint32]bool)
	nameByIfindex := make(map[int]string)
	activeNames := make(map[string]bool)

	for _, s := range sets {
		if len(s.VLANIDs) == 0 {
			continue
		}
		l, err := findHostLink(s.ParentNIC, s.ParentMAC)
		if err != nil {
			klog.Warningf("tcx bypass: skipping parent %s: %v", s.ParentNIC, err)
			continue
		}
		ifidx := l.Attrs().Index
		nameByIfindex[ifidx] = l.Attrs().Name
		activeNames[l.Attrs().Name] = true
		if desiredByIfindex[ifidx] == nil {
			desiredByIfindex[ifidx] = make(map[uint32]bool)
		}
		for _, id := range s.VLANIDs {
			if id > 0 && id < vlanMapEntries {
				desiredByIfindex[ifidx][uint32(id)] = true
			}
		}
	}

	// Explicitly detach & unpin interfaces that no longer have any active dynamic NIC VLANs.
	for ifidx, att := range m.attached {
		if len(desiredByIfindex[ifidx]) == 0 {
			klog.Infof("tcx bypass: detaching and unpinning VLAN bypass from %s (ifindex %d)", att.linkName, ifidx)
			detachAndUnpin(att)
			delete(m.attached, ifidx)
		}
	}

	// Clean up any leftover bpffs pins from a previous node-agent instance for interfaces
	// that no longer have active Dynamic NICs.
	m.cleanupStalePins(activeNames)

	// Attach (or adopt pinned) and update BPF maps for active parent interfaces.
	for ifidx, vlans := range desiredByIfindex {
		att := m.attached[ifidx]
		if att == nil {
			linkName := nameByIfindex[ifidx]
			if m.mode == ModeAuto && !m.hasPinnedBypass(linkName) {
				hasOther, err := hasExternalTCXPrograms(ifidx, 0)
				if err != nil {
					klog.Warningf("tcx bypass: query TCX on %s failed: %v", linkName, err)
					continue
				}
				if !hasOther {
					klog.V(2).Infof("tcx bypass (auto): no TCX programs on %s; skipping bypass attach", linkName)
					continue
				}
			}

			var err error
			att, err = attachOrAdoptInterface(m.pinDir, ifidx, linkName)
			if err != nil {
				return fmt.Errorf("attach TCX VLAN bypass on %s (ifindex %d): %w", linkName, ifidx, err)
			}
			m.attached[ifidx] = att
			klog.Infof("tcx bypass: active at TCX head of %s (ifindex %d, prog_id=%d, pinned=%v)",
				att.linkName, ifidx, att.progID, att.pinned)
		}

		if err := syncVLANMap(att, vlans); err != nil {
			return fmt.Errorf("update TCX VLAN map for %s: %w", att.linkName, err)
		}
	}

	return nil
}

func (m *linuxManager) EnsureHead() error {
	if m.mode == ModeOff {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for ifidx, att := range m.attached {
		ingressOK := isAtTCXHead(ifidx, ebpf.AttachTCXIngress, att.progID)
		egressOK := isAtTCXHead(ifidx, ebpf.AttachTCXEgress, att.progID)
		if ingressOK && egressOK {
			continue
		}

		klog.Infof("tcx bypass: re-attaching at TCX head of %s (ifindex %d) after chain order change", att.linkName, ifidx)
		if !ingressOK {
			reattached, err := replaceLinkAtHead(att.ingressLink, att.prog, ifidx, ebpf.AttachTCXIngress, att.pinPath(pinFileIngress))
			if err != nil {
				return fmt.Errorf("re-attach TCX ingress on %s: %w", att.linkName, err)
			}
			att.ingressLink = reattached
		}
		if !egressOK {
			reattached, err := replaceLinkAtHead(att.egressLink, att.prog, ifidx, ebpf.AttachTCXEgress, att.pinPath(pinFileEgress))
			if err != nil {
				return fmt.Errorf("re-attach TCX egress on %s: %w", att.linkName, err)
			}
			att.egressLink = reattached
		}
	}
	return nil
}

// Close closes process-local FDs without unpinning bpffs objects, keeping the TCX VLAN bypass
// active and hitless across node-agent restarts and rolling upgrades.
func (m *linuxManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ifidx, att := range m.attached {
		closeLocalFDs(att)
		delete(m.attached, ifidx)
	}
	return nil
}

func (a *attachedInterface) pinPath(name string) string {
	if a.pinSubdir == "" {
		return ""
	}
	return filepath.Join(a.pinSubdir, name)
}

func (m *linuxManager) hasPinnedBypass(linkName string) bool {
	if m.pinDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(m.pinDir, linkName, pinFileIngress))
	return err == nil
}

func (m *linuxManager) cleanupStalePins(activeNames map[string]bool) {
	if m.pinDir == "" {
		return
	}
	entries, err := os.ReadDir(m.pinDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || activeNames[entry.Name()] {
			continue
		}
		subdir := filepath.Join(m.pinDir, entry.Name())
		klog.Infof("tcx bypass: cleaning up stale bpffs pins in %s", subdir)
		for _, fname := range []string{pinFileIngress, pinFileEgress} {
			p := filepath.Join(subdir, fname)
			if l, err := link.LoadPinnedLink(p, nil); err == nil {
				_ = l.Unpin()
				_ = l.Close()
			} else {
				_ = os.Remove(p)
			}
		}
		mapPath := filepath.Join(subdir, pinFileMap)
		if mp, err := ebpf.LoadPinnedMap(mapPath, nil); err == nil {
			_ = mp.Unpin()
			_ = mp.Close()
		} else {
			_ = os.Remove(mapPath)
		}
		_ = os.RemoveAll(subdir)
	}
}

func attachOrAdoptInterface(pinDir string, ifindex int, linkName string) (*attachedInterface, error) {
	var pinSubdir string
	canPin := false
	if pinDir != "" {
		pinSubdir = filepath.Join(pinDir, linkName)
		if err := os.MkdirAll(pinSubdir, 0o750); err != nil {
			klog.Warningf("tcx bypass: cannot create bpffs pin dir %s (continuing unpinned): %v", pinSubdir, err)
			pinSubdir = ""
		} else {
			canPin = true
		}
	}

	// 1. Load pinned VLAN allowlist map if present and compatible, else create & pin a new one.
	vlanMap, mapPinned, err := loadOrCreateVLANMap(pinSubdir, canPin)
	if err != nil {
		return nil, err
	}

	// Populate activeVLANs from any existing non-zero entries in the (possibly adopted) map.
	activeVLANs := readActiveVLANs(vlanMap)

	// 2. Load the TCX VLAN bypass program referencing vlanMap.
	insns := BuildVLANBypassProgram(vlanMap.FD())
	prog, err := ebpf.NewProgram(&ebpf.ProgramSpec{
		Name:         "vspan_vlan_bypass",
		Type:         ebpf.SchedCLS,
		License:      "Apache-2.0",
		Instructions: insns,
	})
	if err != nil {
		_ = vlanMap.Close()
		return nil, fmt.Errorf("load TCX VLAN bypass BPF program: %w", err)
	}

	info, err := prog.Info()
	if err != nil {
		_ = prog.Close()
		_ = vlanMap.Close()
		return nil, fmt.Errorf("query loaded BPF program info: %w", err)
	}
	progID, _ := info.ID()

	// 3. Adopt + atomically Update existing pinned TCX links, or attach fresh at Head & pin.
	var ingPin, egPin string
	if mapPinned && pinSubdir != "" {
		ingPin = filepath.Join(pinSubdir, pinFileIngress)
		egPin = filepath.Join(pinSubdir, pinFileEgress)
	}

	ing, ingPinned, err := attachOrUpdateTCXLink(ifindex, ebpf.AttachTCXIngress, prog, ingPin)
	if err != nil {
		_ = prog.Close()
		_ = vlanMap.Close()
		return nil, fmt.Errorf("attach TCX ingress: %w", err)
	}

	eg, egPinned, err := attachOrUpdateTCXLink(ifindex, ebpf.AttachTCXEgress, prog, egPin)
	if err != nil {
		_ = ing.Close()
		_ = prog.Close()
		_ = vlanMap.Close()
		return nil, fmt.Errorf("attach TCX egress: %w", err)
	}

	return &attachedInterface{
		ifindex:     ifindex,
		linkName:    linkName,
		pinSubdir:   pinSubdir,
		pinned:      mapPinned && ingPinned && egPinned,
		vlanMap:     vlanMap,
		prog:        prog,
		progID:      progID,
		ingressLink: ing,
		egressLink:  eg,
		activeVLANs: activeVLANs,
	}, nil
}

func loadOrCreateVLANMap(pinSubdir string, canPin bool) (*ebpf.Map, bool, error) {
	if canPin && pinSubdir != "" {
		mapPath := filepath.Join(pinSubdir, pinFileMap)
		if existing, err := ebpf.LoadPinnedMap(mapPath, nil); err == nil {
			if existing.Type() == ebpf.Array &&
				existing.MaxEntries() == vlanMapEntries &&
				existing.KeySize() == 4 &&
				existing.ValueSize() == 4 {
				klog.Infof("tcx bypass: adopted pinned VLAN map %s", mapPath)
				return existing, true, nil
			}
			// Incompatible map schema; unpin and recreate.
			_ = existing.Unpin()
			_ = existing.Close()
		}
	}

	vlanMap, err := ebpf.NewMap(&ebpf.MapSpec{
		Name:       "vspan_vlans",
		Type:       ebpf.Array,
		KeySize:    4,
		ValueSize:  4,
		MaxEntries: vlanMapEntries,
	})
	if err != nil {
		return nil, false, fmt.Errorf("create VLAN allowlist BPF map: %w", err)
	}

	if canPin && pinSubdir != "" {
		mapPath := filepath.Join(pinSubdir, pinFileMap)
		_ = os.Remove(mapPath)
		if err := vlanMap.Pin(mapPath); err != nil {
			klog.Warningf("tcx bypass: failed to pin VLAN map at %s (continuing unpinned; is bpffs mounted?): %v", mapPath, err)
			return vlanMap, false, nil
		}
		return vlanMap, true, nil
	}
	return vlanMap, false, nil
}

func attachOrUpdateTCXLink(ifindex int, attachType ebpf.AttachType, prog *ebpf.Program, pinPath string) (link.Link, bool, error) {
	if pinPath != "" {
		if existing, err := link.LoadPinnedLink(pinPath, nil); err == nil {
			if info, err := existing.Info(); err == nil && info.TCX() != nil && info.TCX().Ifindex == uint32(ifindex) {
				if err := existing.Update(prog); err == nil {
					klog.Infof("tcx bypass: atomically updated pinned TCX link %s (link_id=%d)", pinPath, info.ID)
					return existing, true, nil
				}
			}
			// Stale or mismatched link; unpin and replace.
			_ = existing.Unpin()
			_ = existing.Close()
		}
	}

	l, err := link.AttachTCX(link.TCXOptions{
		Interface: ifindex,
		Program:   prog,
		Attach:    attachType,
		Anchor:    link.Head(),
	})
	if err != nil {
		return nil, false, err
	}

	if pinPath != "" {
		_ = os.Remove(pinPath)
		if err := l.Pin(pinPath); err != nil {
			klog.Warningf("tcx bypass: failed to pin TCX link at %s (continuing unpinned): %v", pinPath, err)
			return l, false, nil
		}
		return l, true, nil
	}
	return l, false, nil
}

func replaceLinkAtHead(oldLink link.Link, prog *ebpf.Program, ifindex int, attachType ebpf.AttachType, pinPath string) (link.Link, error) {
	if oldLink != nil {
		_ = oldLink.Unpin()
		_ = oldLink.Close()
	}
	l, err := link.AttachTCX(link.TCXOptions{
		Interface: ifindex,
		Program:   prog,
		Attach:    attachType,
		Anchor:    link.Head(),
	})
	if err != nil {
		return nil, err
	}
	if pinPath != "" {
		_ = os.Remove(pinPath)
		if err := l.Pin(pinPath); err != nil {
			klog.Warningf("tcx bypass: failed to re-pin TCX link at %s: %v", pinPath, err)
		}
	}
	return l, nil
}

func readActiveVLANs(vlanMap *ebpf.Map) map[uint32]bool {
	active := make(map[uint32]bool)
	var key, val uint32
	iter := vlanMap.Iterate()
	for iter.Next(&key, &val) {
		if val != 0 {
			active[key] = true
		}
	}
	return active
}

func syncVLANMap(att *attachedInterface, desired map[uint32]bool) error {
	var one uint32 = 1
	var zero uint32 = 0

	for id := range desired {
		if !att.activeVLANs[id] {
			if err := att.vlanMap.Put(&id, &one); err != nil {
				return err
			}
			att.activeVLANs[id] = true
		}
	}
	for id := range att.activeVLANs {
		if !desired[id] {
			if err := att.vlanMap.Put(&id, &zero); err != nil {
				return err
			}
			delete(att.activeVLANs, id)
		}
	}
	return nil
}

func hasExternalTCXPrograms(ifindex int, ignoreID ebpf.ProgramID) (bool, error) {
	for _, attachType := range []ebpf.AttachType{ebpf.AttachTCXIngress, ebpf.AttachTCXEgress} {
		qr, err := link.QueryPrograms(link.QueryOptions{
			Target: ifindex,
			Attach: attachType,
		})
		if err != nil {
			return false, err
		}
		for _, p := range qr.Programs {
			if ignoreID == 0 || p.ID != ignoreID {
				return true, nil
			}
		}
	}
	return false, nil
}

func isAtTCXHead(ifindex int, attachType ebpf.AttachType, expectedID ebpf.ProgramID) bool {
	qr, err := link.QueryPrograms(link.QueryOptions{
		Target: ifindex,
		Attach: attachType,
	})
	if err != nil || len(qr.Programs) == 0 {
		return false
	}
	return qr.Programs[0].ID == expectedID
}

func detachAndUnpin(att *attachedInterface) {
	if att.ingressLink != nil {
		_ = att.ingressLink.Unpin()
		_ = att.ingressLink.Close()
	}
	if att.egressLink != nil {
		_ = att.egressLink.Unpin()
		_ = att.egressLink.Close()
	}
	if att.prog != nil {
		_ = att.prog.Close()
	}
	if att.vlanMap != nil {
		_ = att.vlanMap.Unpin()
		_ = att.vlanMap.Close()
	}
	if att.pinSubdir != "" {
		_ = os.RemoveAll(att.pinSubdir)
	}
}

func closeLocalFDs(att *attachedInterface) {
	if att.ingressLink != nil {
		_ = att.ingressLink.Close()
	}
	if att.egressLink != nil {
		_ = att.egressLink.Close()
	}
	if att.prog != nil {
		_ = att.prog.Close()
	}
	if att.vlanMap != nil {
		_ = att.vlanMap.Close()
	}
}

func findHostLink(parentNIC, parentMAC string) (netlink.Link, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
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
	for _, name := range candidates {
		if l, err := netlink.LinkByName(name); err == nil {
			return l, nil
		}
	}
	return nil, fmt.Errorf("host link for %q (MAC %q) not found", parentNIC, parentMAC)
}
