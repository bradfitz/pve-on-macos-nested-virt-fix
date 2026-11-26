// Copyright (c) 2026 Brad Fitzpatrick
// SPDX-License-Identifier: 0BSD

// Command apple-vz-gic-probe checks whether this machine's GICv3 drops the
// running priority when a KVM guest EOIs a virtual LPI that is no longer in
// a list register.
//
// The GICv3 architecture requires that priority drop. Apple's emulated
// GICv3 in macOS Virtualization.framework doesn't do it, which makes nested
// KVM guests hang on Linux 6.19 and later. KVM can work around Apple's bug
// with the kernel parameter kvm-arm.vgic_v3_group1_trap=1, in which case
// this probe only sees KVM's own emulation.
//
// The probe creates a one-vCPU VM with a GICv3 and an ITS, loads the ITS
// mapping tables with KVM's restore interface, and runs the tiny guest in
// guest.S. That guest acks an LPI, exits to userspace before EOI-ing it (so
// KVM drops the LPI from the list registers), EOIs it, and reports
// ICC_RPR_EL1.
//
// Exit status: 0 if the priority was dropped, 2 if it stayed stuck, 4 if
// the probe can't run here (for example, no /dev/kvm), 1 on other errors.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// KVM ioctl numbers, from include/uapi/linux/kvm.h with the asm-generic
// _IOC encoding used on arm64.
const (
	kvmGetAPIVersion       = 0xAE00
	kvmCreateVM            = 0xAE01
	kvmGetVCPUMmapSize     = 0xAE04
	kvmCreateVCPU          = 0xAE41
	kvmSetUserMemoryRegion = 0x4020AE46
	kvmRun                 = 0xAE80
	kvmSignalMSI           = 0x4020AEA5
	kvmGetOneReg           = 0x4010AEAB
	kvmSetOneReg           = 0x4010AEAC
	kvmARMVCPUInit         = 0x4020AEAE
	kvmARMPreferredTarget  = 0x8020AEAF
	kvmCreateDevice        = 0xC00CAEE0
	kvmSetDeviceAttr       = 0x4018AEE1
)

// Device types, attribute groups, and attributes, from
// arch/arm64/include/uapi/asm/kvm.h.
const (
	kvmDevTypeARMVGICv3  = 7
	kvmDevTypeARMVGICITS = 8

	grpAddr       = 0
	grpDistRegs   = 1
	grpCtrl       = 4
	grpRedistRegs = 5
	grpITSRegs    = 8

	addrTypeV3Dist   = 2
	addrTypeV3Redist = 3
	addrTypeITS      = 4

	ctrlInit          = 0
	ctrlRestoreTables = 2
)

const (
	kvmExitMMIO = 6

	// coreReg is KVM_REG_ARM64 | KVM_REG_SIZE_U64 | KVM_REG_ARM_CORE; a
	// core register's ID adds its offset in struct kvm_regs divided by 4.
	coreReg = 0x6030000000100000
	regPC   = coreReg + 256/4
)

func regX(n int) uint64 { return coreReg + uint64(n)*2 }

// Guest physical memory layout. The GIC addresses match QEMU's virt board.
const (
	gicdBase   = 0x08000000
	itsBase    = 0x08080000
	gicrBase   = 0x080A0000
	doorbell   = 0x0A000000 // unmapped; stores to it exit to userspace
	ramBase    = 0x40000000
	ramSize    = 1 << 20
	propTable  = ramBase + 0x10000 // LPI configuration table
	pendTable  = ramBase + 0x20000 // LPI pending table, 64K aligned
	devTable   = ramBase + 0x30000 // ITS device table
	collTable  = ramBase + 0x40000 // ITS collection table
	ittTable   = ramBase + 0x50000 // ITT for device 0
	cmdQueue   = ramBase + 0x60000 // ITS command queue (unused)
	lpiIntID   = 8192
	lpiPrio    = 0xa0
	idleRPR    = 0xff
	gitsTransl = 0x10040 // GITS_TRANSLATER offset
)

type kvmUserspaceMemoryRegion struct {
	Slot          uint32
	Flags         uint32
	GuestPhysAddr uint64
	MemorySize    uint64
	UserspaceAddr uint64
}

type kvmVCPUInit struct {
	Target   uint32
	Features [7]uint32
}

type kvmCreateDeviceArg struct {
	Type  uint32
	Fd    uint32
	Flags uint32
}

type kvmDeviceAttr struct {
	Flags uint32
	Group uint32
	Attr  uint64
	Addr  uint64
}

type kvmMSI struct {
	AddressLo uint32
	AddressHi uint32
	Data      uint32
	Flags     uint32
	DevID     uint32
	Pad       [12]byte
}

type kvmOneReg struct {
	ID   uint64
	Addr uint64
}

// errSkip means the probe can't run on this machine.
var errSkip = errors.New("skip")

func ioctl(fd int, req uintptr, arg uintptr) (uintptr, error) {
	r, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, arg)
	if e != 0 {
		return r, e
	}
	return r, nil
}

func setAttr(fd int, group uint32, attr uint64, val unsafe.Pointer) error {
	a := kvmDeviceAttr{Group: group, Attr: attr, Addr: uint64(uintptr(val))}
	_, err := ioctl(fd, kvmSetDeviceAttr, uintptr(unsafe.Pointer(&a)))
	return err
}

func setAttr32(fd int, group uint32, attr uint64, v uint32) error {
	return setAttr(fd, group, attr, unsafe.Pointer(&v))
}

func setAttr64(fd int, group uint32, attr uint64, v uint64) error {
	return setAttr(fd, group, attr, unsafe.Pointer(&v))
}

func createDevice(vm int, typ uint32) (int, error) {
	d := kvmCreateDeviceArg{Type: typ}
	if _, err := ioctl(vm, kvmCreateDevice, uintptr(unsafe.Pointer(&d))); err != nil {
		return -1, err
	}
	return int(d.Fd), nil
}

type result struct {
	idle, acked, after, intid uint64
}

func main() {
	res, err := probe()
	switch {
	case errors.Is(err, errSkip):
		fmt.Printf("result: skip (%v)\n", err)
		os.Exit(4)
	case err != nil:
		fmt.Printf("result: error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("ICC_RPR_EL1 idle=%#x acked=%#x after-EOI=%#x\n", res.idle, res.acked, res.after)
	switch {
	case res.intid != lpiIntID || res.acked == res.idle:
		fmt.Printf("result: inconclusive (acked INTID %d didn't raise the running priority)\n", res.intid)
		os.Exit(1)
	case res.after == res.idle:
		fmt.Println("result: ok (EOI dropped the priority)")
	default:
		fmt.Println("result: broken (EOI of an LPI without an LR left the priority stuck)")
		os.Exit(2)
	}
}

func probe() (result, error) {
	var res result
	if runtime.GOARCH != "arm64" {
		return res, fmt.Errorf("%w: %s, not arm64", errSkip, runtime.GOARCH)
	}
	kvm, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return res, fmt.Errorf("%w: /dev/kvm: %v", errSkip, err)
	}
	defer unix.Close(kvm)
	if v, err := ioctl(kvm, kvmGetAPIVersion, 0); err != nil || v != 12 {
		return res, fmt.Errorf("%w: KVM API version %d, %v", errSkip, v, err)
	}
	vmfd, err := ioctl(kvm, kvmCreateVM, 0)
	if err != nil {
		return res, fmt.Errorf("KVM_CREATE_VM: %w", err)
	}
	vm := int(vmfd)
	defer unix.Close(vm)

	mem, err := unix.Mmap(-1, 0, ramSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return res, fmt.Errorf("mmap: %w", err)
	}
	defer unix.Munmap(mem)
	region := kvmUserspaceMemoryRegion{
		GuestPhysAddr: ramBase,
		MemorySize:    ramSize,
		UserspaceAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))),
	}
	if _, err := ioctl(vm, kvmSetUserMemoryRegion, uintptr(unsafe.Pointer(&region))); err != nil {
		return res, fmt.Errorf("KVM_SET_USER_MEMORY_REGION: %w", err)
	}
	copy(mem, guestCode)

	// LPI 8192 at priority 0xa0, group 1, enabled.
	mem[propTable-ramBase] = lpiPrio | 1<<1 | 1<<0
	// ITS tables, in the KVM ITS table ABI revision 0 format
	// (Documentation/virt/kvm/devices/arm-vgic-its.rst).
	le := binary.LittleEndian
	le.PutUint64(mem[devTable-ramBase:], 1<<63|(ittTable>>8)<<5|0) // DTE: valid, ITT, 1 EventID bit
	le.PutUint64(mem[ittTable-ramBase:], uint64(lpiIntID)<<16|0)   // ITE: event 0 -> LPI 8192, ICID 0
	le.PutUint64(mem[collTable-ramBase:], 1<<63|0<<16|0)           // CTE: valid, vCPU 0, ICID 0

	vcpufd, err := ioctl(vm, kvmCreateVCPU, 0)
	if err != nil {
		return res, fmt.Errorf("KVM_CREATE_VCPU: %w", err)
	}
	vcpu := int(vcpufd)
	defer unix.Close(vcpu)
	var init kvmVCPUInit
	if _, err := ioctl(vm, kvmARMPreferredTarget, uintptr(unsafe.Pointer(&init))); err != nil {
		return res, fmt.Errorf("KVM_ARM_PREFERRED_TARGET: %w", err)
	}
	if _, err := ioctl(vcpu, kvmARMVCPUInit, uintptr(unsafe.Pointer(&init))); err != nil {
		return res, fmt.Errorf("KVM_ARM_VCPU_INIT: %w", err)
	}
	mmapSize, err := ioctl(kvm, kvmGetVCPUMmapSize, 0)
	if err != nil {
		return res, fmt.Errorf("KVM_GET_VCPU_MMAP_SIZE: %w", err)
	}
	run, err := unix.Mmap(vcpu, 0, int(mmapSize), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return res, fmt.Errorf("mmap kvm_run: %w", err)
	}
	defer unix.Munmap(run)

	gic, err := createDevice(vm, kvmDevTypeARMVGICv3)
	if err != nil {
		return res, fmt.Errorf("%w: no in-kernel GICv3: %v", errSkip, err)
	}
	defer unix.Close(gic)
	its, err := createDevice(vm, kvmDevTypeARMVGICITS)
	if err != nil {
		return res, fmt.Errorf("%w: no in-kernel ITS: %v", errSkip, err)
	}
	defer unix.Close(its)

	steps := []struct {
		what string
		err  func() error
	}{
		{"GICD address", func() error { return setAttr64(gic, grpAddr, addrTypeV3Dist, gicdBase) }},
		{"GICR address", func() error { return setAttr64(gic, grpAddr, addrTypeV3Redist, gicrBase) }},
		{"ITS address", func() error { return setAttr64(its, grpAddr, addrTypeITS, itsBase) }},
		{"GICv3 init", func() error { return setAttr64(gic, grpCtrl, ctrlInit, 0) }},
		{"ITS init", func() error { return setAttr64(its, grpCtrl, ctrlInit, 0) }},
		// GICD_CTLR: ARE and EnableGrp1.
		{"GICD_CTLR", func() error { return setAttr32(gic, grpDistRegs, 0x0000, 1<<4|1<<1) }},
		// Redistributor of vCPU 0 (MPIDR 0): LPI tables, then EnableLPIs.
		// GICR_PROPBASER IDbits=13 means 14 ID bits, enough for LPI 8192.
		{"GICR_PROPBASER", func() error { return setAttr32(gic, grpRedistRegs, 0x0070, propTable|13) }},
		{"GICR_PROPBASER hi", func() error { return setAttr32(gic, grpRedistRegs, 0x0074, 0) }},
		{"GICR_PENDBASER", func() error { return setAttr32(gic, grpRedistRegs, 0x0078, pendTable) }},
		{"GICR_PENDBASER hi", func() error { return setAttr32(gic, grpRedistRegs, 0x007c, 0) }},
		{"GICR_CTLR", func() error { return setAttr32(gic, grpRedistRegs, 0x0000, 1) }},
		// ITS restore sequence: GITS_CBASER, the other registers, the
		// tables, then GITS_CTLR last.
		{"GITS_CBASER", func() error { return setAttr64(its, grpITSRegs, 0x0080, 1<<63|cmdQueue) }},
		{"GITS_BASER0", func() error { return setAttr64(its, grpITSRegs, 0x0100, 1<<63|devTable) }},
		{"GITS_BASER1", func() error { return setAttr64(its, grpITSRegs, 0x0108, 1<<63|collTable) }},
		{"ITS restore tables", func() error { return setAttr64(its, grpCtrl, ctrlRestoreTables, 0) }},
		{"GITS_CTLR", func() error { return setAttr64(its, grpITSRegs, 0x0000, 1) }},
	}
	for _, s := range steps {
		if err := s.err(); err != nil {
			return res, fmt.Errorf("setting up %s: %w", s.what, err)
		}
	}

	pc := uint64(ramBase)
	reg := kvmOneReg{ID: regPC, Addr: uint64(uintptr(unsafe.Pointer(&pc)))}
	if _, err := ioctl(vcpu, kvmSetOneReg, uintptr(unsafe.Pointer(&reg))); err != nil {
		return res, fmt.Errorf("setting PC: %w", err)
	}

	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		errc <- runGuest(vm, vcpu, run)
	}()
	select {
	case err := <-errc:
		if err != nil {
			return res, err
		}
	case <-time.After(10 * time.Second):
		return res, errors.New("guest timed out")
	}

	for _, r := range []struct {
		dst *uint64
		x   int
	}{{&res.idle, 10}, {&res.acked, 11}, {&res.after, 12}, {&res.intid, 5}} {
		reg := kvmOneReg{ID: regX(r.x), Addr: uint64(uintptr(unsafe.Pointer(r.dst)))}
		if _, err := ioctl(vcpu, kvmGetOneReg, uintptr(unsafe.Pointer(&reg))); err != nil {
			return res, fmt.Errorf("reading x%d: %w", r.x, err)
		}
	}
	res.intid &= 0xffffff
	return res, nil
}

// runGuest runs the vCPU until the guest reports it's done, injecting the
// LPI when the guest says it's ready.
func runGuest(vm, vcpu int, run []byte) error {
	for {
		if _, err := ioctl(vcpu, kvmRun, 0); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("KVM_RUN: %w", err)
		}
		// struct kvm_run: exit_reason at offset 8; the mmio exit's
		// phys_addr at offset 32.
		if reason := binary.LittleEndian.Uint32(run[8:]); reason != kvmExitMMIO {
			return fmt.Errorf("unexpected KVM exit reason %d", reason)
		}
		switch addr := binary.LittleEndian.Uint64(run[32:]); addr {
		case doorbell: // ready: inject event 0 of device 0
			msi := kvmMSI{
				AddressLo: uint32(itsBase + gitsTransl),
				DevID:     0,
				Flags:     1, // KVM_MSI_VALID_DEVID
			}
			if r, err := ioctl(vm, kvmSignalMSI, uintptr(unsafe.Pointer(&msi))); err != nil || r != 1 {
				return fmt.Errorf("KVM_SIGNAL_MSI = %d: %v", r, err)
			}
		case doorbell + 8: // acked, not yet EOI'd: just resume
		case doorbell + 16:
			return nil
		default:
			return fmt.Errorf("unexpected MMIO exit at %#x", addr)
		}
	}
}
