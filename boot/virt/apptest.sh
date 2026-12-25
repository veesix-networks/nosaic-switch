#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Hosted applications, proven on the virtual board (docs/apps.md): an
# application built from NOSaic's own busybox package is installed, limited,
# confined, restarted, updated, rolled back and removed under QEMU, across a
# reboot. The assertions are in apptest.py; this builds what it needs.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
export PATH=$PATH:/usr/local/go/bin
BOARD="${1:-virt-x86_64}"
. "$ROOT/boot/virt/qemulib.sh"
nosaic_qemu_setup "$BOARD"

BB=$(ls -1 out/packages/busybox_*_"$ARCH".nos 2>/dev/null | head -1)
[ -n "$BB" ] || die "build busybox first: make pkg PKG=busybox ARCH=$ARCH"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/rootfs" "$WORK/payload"
tar -xOf "$BB" data.tar.gz | tar -xzf - -C "$WORK/rootfs" 2>/dev/null
# The package's applets are links made at image build; the test's root
# filesystem makes the few it uses.
mkdir -p "$WORK/rootfs/bin"
for a in sh ls cat grep tail tr cut dd sleep touch echo wc nc; do
    [ -e "$WORK/rootfs/bin/$a" ] || ln -s busybox "$WORK/rootfs/bin/$a"
done
GOARCH=$(sed -n 's/^go_arch:[[:space:]]*//p' "arch/$ARCH/arch.yml" | tr -d '"')
go run ./cmd/nosaic app pack "$WORK/rootfs" "$WORK/payload/busybox.tar" "${GOARCH:-amd64}" /bin/sh
cp boot/virt/test/apps/*.yml "$WORK/payload/"
tar -cf "$WORK/payload.tar" -C "$WORK/payload" .
# A copy of the disk: the test installs onto the data partition and reboots,
# and must not leave an application behind in the image it was handed.
cp --sparse=always "$DIR/disk.img" "$WORK/disk.img"

exec python3 boot/virt/apptest.py "$QEMU" "$DIR" "$WORK/disk.img" "$WORK/payload.tar" "$CONSOLE"
