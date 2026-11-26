// Copyright (c) 2026 Brad Fitzpatrick
// SPDX-License-Identifier: 0BSD

// Guest code for apple-vz-gic-probe. It runs at EL1 with the MMU off and
// IRQs masked (the vCPU's reset state). The host has already set up a
// GICv3 with an ITS mapping device 0, event 0 to LPI 8192, and enabled the
// distributor and the redistributor's LPIs.
//
// Each store to the unmapped doorbell page is a full exit to userspace:
//   offset 0:  ready; the host then injects the LPI with KVM_SIGNAL_MSI.
//   offset 8:  the LPI is acked but not yet EOI'd. KVM may now drop its
//              active state and its list register, which is the case
//              Apple's emulated GICv3 gets wrong.
//   offset 16: done; x10, x11, x12 hold ICC_RPR_EL1 when idle, after the
//              ack, and after the EOI.
//
// Build with gen_guest.sh, which writes guest_code.go.

	.text
	.globl	_start
_start:
	mov	x0, #0xff
	msr	S3_0_C4_C6_0, x0	// ICC_PMR_EL1: unmask all priorities
	mov	x0, #1
	msr	S3_0_C12_C12_7, x0	// ICC_IGRPEN1_EL1: enable group 1
	isb
	mrs	x10, S3_0_C12_C11_3	// ICC_RPR_EL1: idle running priority
	movz	x9, #0x0a00, lsl #16	// doorbell at 0x0a000000
	str	xzr, [x9]		// exit: ready

1:	mrs	x4, S3_0_C12_C12_2	// ICC_HPPIR1_EL1
	and	x4, x4, #0xffffff
	cmp	x4, #0x2000		// LPI 8192 pending?
	b.ne	1b

	mrs	x5, S3_0_C12_C12_0	// ICC_IAR1_EL1: ack it
	isb
	mrs	x11, S3_0_C12_C11_3	// running priority while active
	str	xzr, [x9, #8]		// exit: acked, not yet EOI'd

	msr	S3_0_C12_C12_1, x5	// ICC_EOIR1_EL1: EOI it
	isb
	mrs	x12, S3_0_C12_C11_3	// running priority after the EOI
	str	xzr, [x9, #16]		// exit: done

2:	b	2b
