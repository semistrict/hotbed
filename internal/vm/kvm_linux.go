package vm

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// firecrackerDeviceMemoryBase is the guest-physical address Firecracker puts
// device memory at on amd64: just past its 64-bit MMIO window ("mem64 area:
// [0x4000000000-0x7fffffffff]" in its log), at 512 GiB, where the tools pmem
// disk goes first (strace: KVM_SET_USER_MEMORY_REGION slot 1 at
// 0x8000000000). KVM refuses a memory slot past what the host's CPU can
// address, so on a CPU of under 40 physical address bits (a Xeon E-2388G has
// 39) every VM fails to start with "Cannot create pmem device: Cannot set the
// memory regions: Invalid argument" (Vultr's vbm-8c-132gb-v2, 2026-11-29).
const firecrackerDeviceMemoryBase = 0x8000000000

// KVM ioctls (linux/kvm.h).
const (
	kvmCreateVM            = 0xae01     // _IO(KVMIO, 0x01)
	kvmSetUserMemoryRegion = 0x4020ae46 // _IOW(KVMIO, 0x46, struct kvm_userspace_memory_region)
	guestAddressProbeBytes = 2 << 20
)

type kvmUserspaceMemoryRegion struct {
	Slot          uint32
	Flags         uint32
	GuestPhysAddr uint64
	MemorySize    uint64
	UserspaceAddr uint64
}

// CheckGuestAddressSpace fails when this host's KVM cannot map guest memory
// as high as Firecracker puts device memory, which no VM could then boot
// without: it maps a scratch slot where Firecracker maps its first device's
// memory, in a VM of its own, and says what failed.
func CheckGuestAddressSpace() error {
	if runtime.GOARCH != "amd64" {
		return nil // the address above is amd64's layout
	}
	return checkGuestAddress(kvmDevicePath, firecrackerDeviceMemoryBase)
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
