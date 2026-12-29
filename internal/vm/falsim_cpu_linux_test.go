//go:build linux

package vm

import (
	"strings"
	"testing"
)

func fullFalsimV3CPUID() []KVMCPUIDEntry2 {
	return []KVMCPUIDEntry2{
		{Function: 0x1, Index: 0, Ecx: falsimV3Leaf1ECX, Edx: falsimV3Leaf1EDX},
		{Function: 0x7, Index: 0, Ebx: falsimV3Leaf7EBX},
		{Function: 0x80000001, Index: 0, Ecx: falsimV3Ext1ECX, Edx: falsimV3Ext1EDX},
		{Function: 0x80000008, Index: 0, Eax: 48},
	}
}

func TestCheckFalsimL0CPUID(t *testing.T) {
	t.Run("full x86-64-v3 passes", func(t *testing.T) {
		if err := checkFalsimL0CPUID(fullFalsimV3CPUID()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("v3-compat missing only ERMS and PREFETCHW passes", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[1].Ebx &^= falsimCompatHiddenLeaf7EBX
		entries[2].Ecx &^= falsimCompatHiddenExt1ECX
		if err := checkFalsimL0CPUID(entries); err != nil {
			t.Fatalf("v3-compat host should pass, got: %v", err)
		}
	})

	t.Run("ubu2 missing leaf 7 EBX 0x600 (ERMS+INVPCID) fails", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[1].Ebx &^= 0x600 // bit 9 (ERMS) + bit 10 (INVPCID)
		err := checkFalsimL0CPUID(entries)
		if err == nil {
			t.Fatal("expected error for missing leaf 7 EBX bits 0x600")
		}
		if !strings.Contains(err.Error(), "leaf 7 EBX bits 0x600") {
			t.Fatalf("err = %q, want mention of leaf 7 EBX bits 0x600", err)
		}
	})

	t.Run("missing AVX2 fails", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[1].Ebx &^= 1 << 5
		err := checkFalsimL0CPUID(entries)
		if err == nil || !strings.Contains(err.Error(), "leaf 7 EBX bits 0x20") {
			t.Fatalf("err = %v, want leaf 7 EBX bits 0x20", err)
		}
	})

	t.Run("missing leaf 1 fails", func(t *testing.T) {
		entries := fullFalsimV3CPUID()[1:]
		if err := checkFalsimL0CPUID(entries); err == nil {
			t.Fatal("expected error when leaf 1 is absent")
		}
	})

	t.Run("physical address bits below 39 fails", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[3].Eax = 36
		err := checkFalsimL0CPUID(entries)
		if err == nil || !strings.Contains(err.Error(), "36 physical address bits") {
			t.Fatalf("err = %v, want physical address bits error", err)
		}
	})

	t.Run("missing leaf 0x80000008 fails", func(t *testing.T) {
		entries := fullFalsimV3CPUID()[:3]
		if err := checkFalsimL0CPUID(entries); err == nil {
			t.Fatal("expected error when leaf 0x80000008 is absent")
		}
	})
}
