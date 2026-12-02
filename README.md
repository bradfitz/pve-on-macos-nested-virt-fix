# pve-on-macos-nested-virt-fix

> [!IMPORTANT]
> **Apple fixed this bug in macOS 27.2. This repo is archived; you no longer
> need it.**
>
> Verified on macOS 27.2.1 on an M4 Mac mini (VM firmware `2167.0.0.0.0`):
> `apple-vz-gic-probe` reports the running priority dropping correctly, and
> a nested Debian 13 guest boots to a login prompt, handles thousands of
> virtio MSI-X interrupts, and shuts down cleanly, on a PVE node running
> `proxmox-kernel-7.0.14-30-pve` **without** `kvm-arm.vgic_v3_group1_trap=1`.
> The same node on macOS 26.7.3 (VM firmware `2103.160.2.0.0`) still had the
> bug.
>
> **If you installed this package:** update the Mac to macOS 27.2 or later,
> then on each PVE node run `apt purge pve-on-macos-nested-virt-fix` and
> reboot. Removing the package regenerates the GRUB config without the trap.
> Don't count on the package turning the trap off by itself after the
> update: a node that boots with the trap can't probe Apple's behavior, so
> it keeps the trap.

Want to run Proxmox Virtual Environment (PVE) on a Mac Mini cluster, using
macOS nested virtualization? This helps.

## The problem

Apple silicon Macs (M3 and later, on macOS 15 and later) can run a Linux VM
with nested virtualization, using Apple's Virtualization.framework (for
example with `tart run --nested`). That Linux VM can then be a KVM host,
such as a Proxmox VE node, running its own guests.

With a Linux 6.19 or later kernel on that KVM host, which includes
`proxmox-kernel-7.0` and later, those nested guests hang during boot. One
vCPU stops taking interrupts entirely, and the guest reports a hard lockup:

```
watchdog: CPU1: Watchdog detected hard LOCKUP on cpu 0
After 10 seconds, these CPUS still haven't responded to the NMI: 0
```

**This is a bug in Apple's macOS Virtualization.framework, not in Linux.**
Apple's emulated GICv3 interrupt controller does not drop the CPU's running
priority when a guest ends (EOIs) a virtual LPI (an MSI) that is no longer
in a list register. The GICv3 architecture requires that priority drop, and
Linux's KVM relies on it since 6.19 (commit 73c9726975af, "KVM: arm64:
GICv3: Drop LPI active state when folding LRs"). On Apple's implementation,
the running priority stays stuck, so the vCPU never sees another interrupt
at that priority, which on Linux is every interrupt.

The Linux KVM/arm64 maintainer, Marc Zyngier, says this is a known bug in
Apple's hypervisor that has been reported to Apple several times, met with
"a deafening silence", and must be fixed by Apple in macOS, not worked
around in every guest. See his reply:
<https://lore.kernel.org/all/86y0agx9om.wl-maz@kernel.org/>

If you hit this, please report it to Apple too, with Feedback Assistant.

## The workaround

Marc's suggested workaround is to boot the KVM host (the PVE node) with
`kvm-arm.vgic_v3_group1_trap=1`. KVM then traps the guest's GICv3 group-1
CPU interface accesses and emulates them itself, including the priority
drop Apple skips. It costs some performance per interrupt. Measured on a
PVE node on an M5 Pro Mac mini, with a 2-vCPU guest and the same kernel
with and without the trap:

| Workload | Cost of the trap |
|---|---|
| 4K random reads, one at a time | about 11% more latency (~4 µs per interrupt) |
| 4K random reads, 32 in flight | about 12% fewer IOPS (none measured at 4 vCPUs) |
| 1 MB sequential reads | 5 to 10% less throughput |
| Guest-to-node network (iperf3) | about 5% less throughput |

Setting the parameter by hand works, but it would stay on even after Apple
fixes macOS. This package sets it only when it's actually needed.

## What this package does

It installs a small boot-time check that runs before Proxmox starts any
guests:

1. If the machine isn't an arm64 Apple Virtualization.framework VM with
   `/dev/kvm`, it does nothing.
2. Otherwise it reads the VM firmware version (DMI `bios_version`, which
   changes with macOS updates) and looks for a cached answer in
   `/var/lib/apple-vz-gic/`.
3. With no cached answer, it runs `apple-vz-gic-probe`, which takes about
   20 ms. The probe starts a throwaway one-vCPU KVM VM, has it take an LPI,
   forces an exit before the EOI so KVM drops the LPI from the list
   registers, does the EOI, and checks whether the running priority dropped
   (`ICC_RPR_EL1`).
4. If the firmware is broken, it caches that, has GRUB add
   `kvm-arm.vgic_v3_group1_trap=1` (through
   `/etc/default/grub.d/apple-vz-gicv3.cfg`), and reboots once. If it's
   fine, it caches that and does nothing.

So each new macOS firmware version costs one probe and at most one extra
reboot. Kernels older than 6.19 never trigger the bug, so they never get
the trap. (A node already booted with the trap can't probe, so it doesn't
notice a macOS update that fixes the bug; see the note at the top.)

## Install

On each PVE node, as root:

```sh
curl -fsSLO https://github.com/bradfitz/pve-on-macos-nested-virt-fix/releases/latest/download/pve-on-macos-nested-virt-fix_arm64.deb &&
dpkg -i pve-on-macos-nested-virt-fix_arm64.deb
```

The install probes right away. If it says to reboot, reboot. After that,
it's automatic.

To see what it decided:

```sh
journalctl -b -u apple-vz-gic-check
cat /var/lib/apple-vz-gic/*
```

To force the trap on or off regardless of the probe, set
`APPLE_VZ_GIC_TRAP=1` or `APPLE_VZ_GIC_TRAP=0` in `/etc/default/grub`, then
run `update-grub` and reboot.

To uninstall, `apt remove pve-on-macos-nested-virt-fix` (or `apt purge` to
also forget the cached results), then reboot.

## Affected versions

| | Affected | Not affected |
|---|---|---|
| KVM host kernel | Linux 6.19 and later, including `proxmox-kernel-7.0` and `proxmox-kernel-7.3` | Linux 6.18 and earlier, including `proxmox-kernel-6.17` and Debian 13's 6.12 |
| macOS | 26.6.2 (M4 Pro Mac mini), 26.7.3 (M4 Mac mini, VM firmware `2103.160.2.0.0`), and 27.0 (M5 Pro Mac mini, VM firmware `2164.0.0.0.0`), all verified broken | 27.2 and later; verified fixed on 27.2.1 (M4 Mac mini, VM firmware `2167.0.0.0.0`) |

Bare-metal Linux on Apple silicon (Asahi Linux) is not affected. There,
Linux's own KVM already traps these registers on Apple CPUs.

## Limitations

- Only GRUB-booted nodes are handled. Nodes that boot with
  `proxmox-boot-tool` and systemd-boot read `/etc/kernel/cmdline` instead,
  where you'd add `kvm-arm.vgic_v3_group1_trap=1` by hand.
- The probe can only see Apple's behavior while the trap is off, so it runs
  only on boots without the trap, and only on Linux 6.19 or later.

## License

[0BSD](LICENSE): use, copy, modify, and redistribute it however you like,
under any license (including Proxmox's AGPLv3), with no attribution
required. If it's useful in Proxmox VE itself or anywhere else, take it.
