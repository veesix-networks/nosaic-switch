# Installing NOSaic on the Edgecore AS7712-32X

There is no tested install to disk for this board yet. This page is the RAM
boot, which is the only path that has been run: it writes nothing to the
switch, and a power cycle returns to whatever was installed.

## Before you start

The RAM boot destroys nothing. Do not run the `onie-sfx` installer on this
board yet: it has only been used on legacy-BIOS boards, this one boots by UEFI
with an EFI system partition on `sda1`, and what it would do to that layout is
untested. In ONIE's menu, never choose `Uninstall OS`.

## Console

The RJ45 console port, 115200 baud, 8 data bits, no parity, 1 stop bit, no
flow control. It is `ttyS1` to Linux.

## Getting the image onto the box

Build the RAM-boot files (see [build](build.md)) and serve `vmlinuz` and
`initramfs.cpio.gz` over HTTP from a machine the switch's management port can
reach.

## Booting

1. Power on, and at the GRUB menu (a five second timer) choose `ONIE`, then
   `ONIE: Rescue`. `ONIE: Install OS` works as well: press Enter at its
   console and run `onie-stop`.
2. ONIE takes an address on the management port by DHCP. Fetch the two files:

   ```sh
   cd /tmp
   wget http://<server>/vmlinuz http://<server>/initramfs.cpio.gz
   ```

3. Load and start them:

   ```sh
   kexec -l /tmp/vmlinuz --initrd=/tmp/initramfs.cpio.gz \
     --command-line="console=ttyS1,115200n8 net.ifnames=0 biosdevname=0 panic=10 reboot=p memmap=64M\$0x70000000 iomem=relaxed"
   kexec -e
   ```

   The kernel prints `Linux version 6.12` and, a few seconds later,
   `NOSAIC-BOOT userspace reached (ram)` and a login prompt.

## First boot

Log in as `admin`; there is no password. The datapath takes about 75 seconds
to bring the chip up. Then:

```sh
doas nosaic show ports
```

lists `swp1` to `swp32`, each `up` where a cable is in the cage. The
management port is not configured by the image:

```sh
doas ip link set eth0 up
doas ip addr add <address>/<length> dev eth0
```
