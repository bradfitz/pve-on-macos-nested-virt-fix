#!/bin/sh
# Copyright (c) 2026 Brad Fitzpatrick
# SPDX-License-Identifier: 0BSD
# postinst: enable the boot-time check and probe now. The probe only runs a
# throwaway 1-vCPU test VM; it never reboots from here.
set -e
if command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
	systemctl enable apple-vz-gic-check.service || true
fi
/usr/sbin/apple-vz-gic-check --no-reboot || true
if command -v update-grub >/dev/null 2>&1; then
	update-grub || true
fi
