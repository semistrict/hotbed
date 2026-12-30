package vm

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// firecrackerDeviceMemoryTop is the start of the last 2 MiB of Firecracker's
// 64-bit MMIO window on amd64 ("mem64 area: [0x4000000000-0x7fffffffff]" in
// its log), where it maps device memory: cladefs's DAX windows. KVM refuses
// a memory slot past what the host's CPU can address, so on a CPU of too few
// physical address bits no VM could boot. (Firecracker maps virtio-pmem past
// this window, at 512 GiB, which is why the tools disk is virtio-blk: a Xeon
// E-2388G's 39 bits reach the window but not past it, issue 54.)
const firecrackerDeviceMemoryTop = 0x7fffffffff + 1 - guestAddressProbeBytes

// KVM ioctls (linux/kvm.h).
const (
	kvmCreateVM             = 0xae01     // _IO(KVMIO, 0x01)
	kvmGetSupportedCPUID    = 0xc008ae05 // _IOWR(KVMIO, 0x05, struct kvm_cpuid2)
	kvmSetUserMemoryRegion  = 0x4020ae46 // _IOW(KVMIO, 0x46, struct kvm_userspace_memory_region)
	guestAddressProbeBytes  = 2 << 20
	falsimExtrasAddressBits = 39 // falsim-vmm::EXTRAS_ADDRESS_BITS on x86_64
)

// KVMCPUIDEntry2 matches struct kvm_cpuid_entry2 in <linux/kvm.h>.
type KVMCPUIDEntry2 struct {
	Function uint32
	Index    uint32
	Flags    uint32
	Eax      uint32
	Ebx      uint32
	Ecx      uint32
	Edx      uint32
	Padding  [3]uint32
}

type kvmUserspaceMemoryRegion struct {
	Slot          uint32
	Flags         uint32
	GuestPhysAddr uint64
	MemorySize    uint64
	UserspaceAddr uint64
}

// CheckGuestAddressSpace fails when this host's KVM cannot map guest memory
// as high as Firecracker puts device memory, which no VM could then boot
// without: it maps a scratch slot at the top of the window Firecracker maps
// device memory in, in a VM of its own, and says what failed.
func CheckGuestAddressSpace() error {
	if runtime.GOARCH != "amd64" {
		return nil // the address above is amd64's layout
	}
	return checkGuestAddress(kvmDevicePath, firecrackerDeviceMemoryTop)
}

const kvmDevicePath = "/dev/kvm"

func checkGuestAddress(dev string, gpa uint64) error {
	kvm, err := os.OpenFile(dev, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dev, err)
	}
	defer kvm.Close()
	vmfd, _, errno := unix.Syscall(unix.SYS_IOCTL, kvm.Fd(), kvmCreateVM, 0)
	if errno != 0 {
		return fmt.Errorf("create a KVM VM: %w", errno)
	}
	defer unix.Close(int(vmfd))
	mem, err := unix.Mmap(-1, 0, guestAddressProbeBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		return fmt.Errorf("map scratch guest memory: %w", err)
	}
	defer unix.Munmap(mem)
	region := kvmUserspaceMemoryRegion{
		GuestPhysAddr: gpa,
		MemorySize:    guestAddressProbeBytes,
		UserspaceAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))),
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, vmfd, kvmSetUserMemoryRegion, uintptr(unsafe.Pointer(&region))); errno != 0 {
		return fmt.Errorf("this host's KVM cannot map guest memory at %#x, where Firecracker puts device memory (its CPU addresses too little physical memory: %s): no VM can boot here: %w",
			gpa, physicalAddressBits(), errno)
	}
	return nil
}

// physicalAddressBits is what /proc/cpuinfo says of the CPU's address
// sizes, for the error above.
func physicalAddressBits() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "address sizes unknown"
	}
	const key = "address sizes\t: "
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), key); ok {
			return v
		}
	}
	return "address sizes unknown"
}

// CheckFalsimL0CPUModel reports whether this host's KVM exposes the CPU
// features and physical address bits required by Falsim's fixed x86-64-v3 or
// v3-compat CPU model (matching falsim-vmm/src/cpu.rs and extras_for).
// fullV3 is true when the host supports the full x86-64-v3 model including
// ERMS (leaf 7 EBX bit 9) and PREFETCHW (leaf 0x80000001 ECX bit 8), and false
// when it only supports v3-compat. Non-amd64 Linux hosts use the host CPU model
// and return (true, nil).
func CheckFalsimL0CPUModel() (fullV3 bool, err error) {
	if runtime.GOARCH != "amd64" {
		return true, nil
	}
	entries, err := kvmSupportedCPUID(kvmDevicePath)
	if err != nil {
		return false, err
	}
	return checkFalsimL0CPUIDModel(entries)
}

// CheckFalsimL0CPU reports whether this host's KVM exposes the CPU features and
// physical address bits required by Falsim's default fixed x86-64-v3 / v3-compat
// CPU model (matching falsim-vmm/src/cpu.rs and extras_for). Non-amd64 Linux
// hosts use the host CPU model and return nil (#20827).
func CheckFalsimL0CPU() error {
	_, err := CheckFalsimL0CPUModel()
	return err
}

func kvmSupportedCPUID(dev string) ([]KVMCPUIDEntry2, error) {
	kvm, err := os.OpenFile(dev, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dev, err)
	}
	defer kvm.Close()

	var small struct {
		Nent    uint32
		Padding uint32
		Entries [256]KVMCPUIDEntry2
	}
	small.Nent = uint32(len(small.Entries))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, kvm.Fd(), kvmGetSupportedCPUID, uintptr(unsafe.Pointer(&small)))
	if errno == 0 {
		n := min(int(small.Nent), len(small.Entries))
		out := make([]KVMCPUIDEntry2, n)
		copy(out, small.Entries[:n])
		return out, nil
	}
	if errno != unix.E2BIG {
		return nil, fmt.Errorf("KVM_GET_SUPPORTED_CPUID on %s: %w", dev, errno)
	}

	var large struct {
		Nent    uint32
		Padding uint32
		Entries [1024]KVMCPUIDEntry2
	}
	large.Nent = uint32(len(large.Entries))
	_, _, errno = unix.Syscall(unix.SYS_IOCTL, kvm.Fd(), kvmGetSupportedCPUID, uintptr(unsafe.Pointer(&large)))
	if errno != 0 {
		return nil, fmt.Errorf("KVM_GET_SUPPORTED_CPUID on %s: %w", dev, errno)
	}
	n := min(int(large.Nent), len(large.Entries))
	out := make([]KVMCPUIDEntry2, n)
	copy(out, large.Entries[:n])
	return out, nil
}

func cpuidBitMask(bits ...uint) uint32 {
	var m uint32
	for _, b := range bits {
		m |= 1 << b
	}
	return m
}

// Feature masks matching falsim-vmm/src/cpu.rs (Features::V3 and COMPAT_HIDDEN).
var (
	falsimV3Leaf1ECX = cpuidBitMask(0, 1, 9, 12, 13, 19, 20, 22, 23, 25, 26, 28, 29)
	falsimV3Leaf1EDX = cpuidBitMask(0, 1, 2, 3, 5, 6, 7, 8, 9, 11, 12, 13, 14, 15, 16, 17, 19, 23, 24, 25, 26)
	falsimV3Leaf7EBX = cpuidBitMask(0, 3, 5, 7, 8, 9, 10)
	falsimV3Ext1ECX  = cpuidBitMask(0, 5, 8)
	falsimV3Ext1EDX  = cpuidBitMask(11, 20, 26, 29)

	// Bits v3-compat hides, so a host lacking only these still runs without --cpu host.
	falsimCompatHiddenLeaf7EBX = uint32(1 << 9) // ERMS
	falsimCompatHiddenExt1ECX  = uint32(1 << 8) // PREFETCHW
)

func checkFalsimL0CPUID(entries []KVMCPUIDEntry2) error {
	_, err := checkFalsimL0CPUIDModel(entries)
	return err
}

func checkFalsimL0CPUIDModel(entries []KVMCPUIDEntry2) (fullV3 bool, err error) {
	find := func(fn uint32) (KVMCPUIDEntry2, bool) {
		for _, e := range entries {
			if e.Function == fn && e.Index == 0 {
				return e, true
			}
		}
		return KVMCPUIDEntry2{}, false
	}

	leaf1, ok := find(0x1)
	if !ok {
		return false, fmt.Errorf("KVM supported CPUID has no leaf 1")
	}
	leaf7, _ := find(0x7)
	ext1, _ := find(0x80000001)

	lackLeaf1ECX := falsimV3Leaf1ECX &^ leaf1.Ecx
	lackLeaf1EDX := falsimV3Leaf1EDX &^ leaf1.Edx
	lackLeaf7EBX := falsimV3Leaf7EBX &^ leaf7.Ebx
	lackExt1ECX := falsimV3Ext1ECX &^ ext1.Ecx
	lackExt1EDX := falsimV3Ext1EDX &^ ext1.Edx

	// Accept both full x86-64-v3 and v3-compat (missing only ERMS / PREFETCHW).
	if lackLeaf1ECX != 0 ||
		lackLeaf1EDX != 0 ||
		(lackLeaf7EBX&^falsimCompatHiddenLeaf7EBX) != 0 ||
		(lackExt1ECX&^falsimCompatHiddenExt1ECX) != 0 ||
		lackExt1EDX != 0 {
		var parts []string
		for _, reg := range []struct {
			name string
			bits uint32
		}{
			{"leaf 1 ECX", lackLeaf1ECX},
			{"leaf 1 EDX", lackLeaf1EDX},
			{"leaf 7 EBX", lackLeaf7EBX},
			{"leaf 0x80000001 ECX", lackExt1ECX},
			{"leaf 0x80000001 EDX", lackExt1EDX},
		} {
			if reg.bits != 0 {
				parts = append(parts, fmt.Sprintf("%s bits %#x", reg.name, reg.bits))
			}
		}
		return false, fmt.Errorf("this CPU lacks the x86-64-v3 model's %s", strings.Join(parts, ", "))
	}

	addrLeaf, ok := find(0x80000008)
	if !ok {
		return false, fmt.Errorf("KVM supported CPUID has no leaf 0x80000008")
	}
	physBits := addrLeaf.Eax & 0xff
	if physBits < falsimExtrasAddressBits {
		return false, fmt.Errorf("this CPU reaches %d physical address bits, where the x86-64-v3 model needs %d", physBits, falsimExtrasAddressBits)
	}
	return lackLeaf7EBX == 0 && lackExt1ECX == 0, nil
}
