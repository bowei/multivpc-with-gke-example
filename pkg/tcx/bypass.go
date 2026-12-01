package tcx

import (
	"fmt"

	"github.com/cilium/ebpf/asm"
)

const (
	// ModeOff disables the TCX VLAN-bypass eBPF fallback.
	ModeOff = "off"
	// ModeAuto attaches TCX VLAN-bypass only on parent links that already have TCX programs
	// attached (e.g. GKE Dataplane V2 Cilium/anetd on eth0).
	ModeAuto = "auto"
	// ModeOn unconditionally attaches TCX VLAN-bypass on every parent link with active Dynamic NIC VLANs.
	ModeOn = "on"

	// DefaultPinDir is the default bpffs directory where the VLAN allowlist map and TCX links are pinned
	// so node-agent restarts and rolling upgrades are hitless.
	DefaultPinDir = "/sys/fs/bpf/vpc-span"
)

// ValidateMode validates a --tcx-vlan-bypass CLI flag value.
func ValidateMode(mode string) error {
	switch mode {
	case ModeOff, ModeAuto, ModeOn:
		return nil
	default:
		return fmt.Errorf("invalid tcx-vlan-bypass mode %q (expected off|auto|on)", mode)
	}
}

// ParentVLANSet represents a host parent interface and the set of active Dynamic NIC VLAN IDs on it.
type ParentVLANSet struct {
	ParentNIC string // e.g. "nic0"
	ParentMAC string // MAC from GCE Metadata Server
	VLANIDs   []int64
}

// Manager manages optional TCX VLAN-bypass eBPF hooks on host parent interfaces.
type Manager interface {
	// Sync updates active VLAN bypass maps and attaches/detaches TCX hooks as needed.
	Sync(sets []ParentVLANSet) error
	// EnsureHead verifies attached TCX bypass links remain at the head of each TCX chain
	// (re-attaching at head if Cilium/anetd restarted ahead of them).
	EnsureHead() error
	// Close detaches all TCX links and frees eBPF resources.
	Close() error
}

// Linux uapi/linux/bpf.h struct __sk_buff field byte offsets.
const (
	skbOffVLANPresent = 20
	skbOffVLANTCI     = 24
	skbOffData        = 76
	skbOffDataEnd     = 80

	ethOffProto = 12
	ethOffTCI   = 14
	ethVLANHdr  = 16

	ethP8021Q  = 0x8100
	ethP8021AD = 0x88a8

	tcxPass = 0  // TCX_PASS: accept packet & short-circuit remaining TCX programs
	tcxNext = -1 // TCX_NEXT: continue to next TCX program (e.g. Cilium)
)

// BuildVLANBypassProgram constructs a minimal BPF_PROG_TYPE_SCHED_CLS TCX program that:
//  1. Extracts the 802.1Q VLAN ID from either skb->vlan_tci (when skb->vlan_present != 0)
//     or the inline 802.1Q/802.1AD Ethernet header (when VLAN offload is disabled, e.g. gVNIC).
//  2. Looks up vlan_id in the BPF_MAP_TYPE_ARRAY referenced by mapFD.
//  3. Returns TCX_PASS (0) if the VLAN ID is active, short-circuiting Cilium's VLAN filter.
//  4. Returns TCX_NEXT (-1) for all untagged or non-matching packets so Cilium processes them normally.
func BuildVLANBypassProgram(mapFD int) asm.Instructions {
	return asm.Instructions{
		// R2 = skb->vlan_present
		asm.LoadMem(asm.R2, asm.R1, skbOffVLANPresent, asm.Word),
		asm.JEq.Imm(asm.R2, 0, "check_inline_vlan"),

		// Offloaded VLAN tag path: R3 = skb->vlan_tci & 0x0fff
		asm.LoadMem(asm.R3, asm.R1, skbOffVLANTCI, asm.Word),
		asm.And.Imm(asm.R3, 0x0fff),
		asm.Ja.Label("lookup_vlan"),

		// Inline 802.1Q header path (used by gVNIC where tx/rx-vlan-offload is off):
		asm.LoadMem(asm.R2, asm.R1, skbOffData, asm.Word).WithSymbol("check_inline_vlan"),
		asm.LoadMem(asm.R3, asm.R1, skbOffDataEnd, asm.Word),
		asm.Mov.Reg(asm.R4, asm.R2),
		asm.Add.Imm(asm.R4, ethVLANHdr),
		asm.JGT.Reg(asm.R4, asm.R3, "return_next"),

		// R4 = ntohs(eth->h_proto)
		asm.LoadMem(asm.R4, asm.R2, ethOffProto, asm.Half),
		asm.HostTo(asm.BE, asm.R4, asm.Half),
		asm.JEq.Imm(asm.R4, ethP8021Q, "read_inline_tci"),
		asm.JEq.Imm(asm.R4, ethP8021AD, "read_inline_tci"),
		asm.Ja.Label("return_next"),

		// R3 = ntohs(*(u16 *)(data + 14)) & 0x0fff
		asm.LoadMem(asm.R3, asm.R2, ethOffTCI, asm.Half).WithSymbol("read_inline_tci"),
		asm.HostTo(asm.BE, asm.R3, asm.Half),
		asm.And.Imm(asm.R3, 0x0fff),

		// Store u32 key on stack at FP-4 and call bpf_map_lookup_elem(map, &key)
		asm.StoreMem(asm.RFP, -4, asm.R3, asm.Word).WithSymbol("lookup_vlan"),
		asm.LoadMapPtr(asm.R1, mapFD),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.FnMapLookupElem.Call(),

		// If lookup returned NULL or *val == 0 -> TCX_NEXT
		asm.JEq.Imm(asm.R0, 0, "return_next"),
		asm.LoadMem(asm.R1, asm.R0, 0, asm.Word),
		asm.JEq.Imm(asm.R1, 0, "return_next"),

		// Matched active vpc-span VLAN ID -> TCX_PASS (short-circuit TCX chain)
		asm.Mov.Imm(asm.R0, tcxPass),
		asm.Return(),

		// Default: continue TCX chain to Cilium
		asm.Mov.Imm(asm.R0, tcxNext).WithSymbol("return_next"),
		asm.Return(),
	}
}
