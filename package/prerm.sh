#!/bin/sh
# Copyright (c) 2026 Brad Fitzpatrick
# SPDX-License-Identifier: 0BSD
# prerm: stop running the boot-time check.
set -e
if [ "$1" = remove ] && command -v systemctl >/dev/null 2>&1; then
	systemctl disable apple-vz-gic-check.service || true
fi
