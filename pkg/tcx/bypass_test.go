package tcx

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"strings"
	"testing"

	"github.com/cilium/ebpf/asm"
)

func TestValidateMode(t *testing.T) {
	for _, valid := range []string{ModeOff, ModeAuto, ModeOn} {
		if err := ValidateMode(valid); err != nil {
			t.Fatalf("ValidateMode(%q) unexpected error: %v", valid, err)
		}
	}
	if err := ValidateMode("bogus"); err == nil {
		t.Fatalf("expected error for invalid mode")
	}
}

func TestBuildVLANBypassProgram(t *testing.T) {
	insns := BuildVLANBypassProgram(3)
	if len(insns) < 15 {
		t.Fatalf("expected full TCX bypass instruction sequence, got %d insns", len(insns))
	}
	last := insns[len(insns)-1]
	if last.OpCode.JumpOp() != asm.Exit {
		t.Fatalf("expected final instruction to be Exit, got %v", last)
	}

	// Verify all opcodes and jump targets marshal cleanly; on non-Linux hosts
	// cilium/ebpf rejects Linux BPF helper calls (FnMapLookupElem) as expected.
	var buf bytes.Buffer
	err := insns.Marshal(&buf, binary.LittleEndian)
	if err != nil {
		if runtime.GOOS != "linux" && strings.Contains(err.Error(), "FnMapLookupElem") {
			return
		}
		t.Fatalf("failed to marshal TCX BPF instructions: %v", err)
	}
	if buf.Len() == 0 {
		t.Fatalf("expected non-empty marshaled BPF bytecode")
	}
}
