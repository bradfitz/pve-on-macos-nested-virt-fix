#!/bin/sh
# Copyright (c) 2026 Brad Fitzpatrick
# SPDX-License-Identifier: 0BSD
# postrm: the grub drop-in is gone now, so regenerate the grub config to
# drop kvm-arm.vgic_v3_group1_trap=1. On purge, also forget cached probe
# results.
set -e
case "$1" in
remove|purge)
	if command -v update-grub >/dev/null 2>&1; then
		update-grub || true
	fi ;;
esac
if [ "$1" = purge ]; then
	rm -rf /var/lib/apple-vz-gic
fi
if command -v systemctl >/dev/null 2>&1; then
	systemctl daemon-reload || true
fi
