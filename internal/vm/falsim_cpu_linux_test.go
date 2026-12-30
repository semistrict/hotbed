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
	t.Run("full x86-64-v3 passes with fullV3=true", func(t *testing.T) {
		fullV3, err := checkFalsimL0CPUIDModel(fullFalsimV3CPUID())
		if err != nil || !fullV3 {
			t.Fatalf("checkFalsimL0CPUIDModel(full v3) = (%v, %v), want (true, nil)", fullV3, err)
		}
	})

	t.Run("v3-compat missing ERMS passes with fullV3=false", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[1].Ebx &^= falsimCompatHiddenLeaf7EBX
		fullV3, err := checkFalsimL0CPUIDModel(entries)
		if err != nil || fullV3 {
			t.Fatalf("v3-compat host missing ERMS = (%v, %v), want (false, nil)", fullV3, err)
		}
	})

	t.Run("v3-compat missing only ERMS and PREFETCHW passes with fullV3=false", func(t *testing.T) {
		entries := fullFalsimV3CPUID()
		entries[1].Ebx &^= falsimCompatHiddenLeaf7EBX
		entries[2].Ecx &^= falsimCompatHiddenExt1ECX
		fullV3, err := checkFalsimL0CPUIDModel(entries)
		if err != nil || fullV3 {
			t.Fatalf("v3-compat host should pass with fullV3=false, got (%v, %v)", fullV3, err)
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
