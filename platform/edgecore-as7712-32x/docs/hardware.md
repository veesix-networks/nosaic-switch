# Edgecore AS7712-32X: hardware reference

How this switch is built and how NOSaic drives it, for somebody changing the
datapath or debugging silicon.

## At a glance

| | |
|---|---|
| Switch chip | Broadcom BCM56960 (Tomahawk), `14e4:b960` rev `0x12`, at `0000:01:00.0` and `.1` |
| CPU | Intel Atom C2538 (Rangeley), 4 cores |
| Memory | 16 GiB |
| Storage | 60 GiB SATA SSD |
| Management NIC | Intel I354 (`igb`) at `00:14.0`, `eth0` |
| Front panel | 32x QSFP28 |
| Firmware | AMI UEFI, ONIE |

## Boot chain

UEFI firmware, GRUB2 from the EFI system partition, then ONIE or the installed
OS. The disk as shipped with a vendor OS:

| Partition | Label |
|---|---|
| `sda1` | EFI System |
| `sda2` | ONIE-BOOT |
| `sda3` | ACCTON-DIAG |
| `sda4`, `sda5` | the installed OS |

## The register window is not BAR0

On the Trident boards the CMIC registers are BAR0. Tomahawk reaches its CMIC
through an iProc PCIe-to-AXI bridge:

| BAR | Size | What |
|---|---|---|
| 0 | 32 KiB | the bridge's own registers |
| 2 | 8 MiB | the CMIC |

Broadcom's kernel driver finds this from the device's vendor-specific PCIe
capability (`systems/bde/shared/shbde_pci.c:151`, `shbde_pci_is_iproc`) and
then configures the bridge (`systems/bde/shared/shbde_iproc.c:218`,
`shbde_iproc_paxb_init`). `datapath/th/bde.c` does the same for a
little-endian host on INTx: it selects the bridge's endianness, reads which
PCIe core the host is on, enables DMA to host memory with the upper address
bits that core uses, and enables INTx from the CMIC. Mapping BAR0 as the
register window instead fails inside `soc_reset_init` with every S-channel
operation timing out.

## Memory decode is off after a kexec

With no kernel driver bound, nothing has enabled the device: its PCI command
register reads `0x0004` and every BAR read returns all-ones, which the SDK
reports as S-channel timeouts with `CMIC_SCHAN_CTRL 0xffffffff`. The datapath
writes `1` to the device's sysfs `enable` before it maps anything.

## The DMA pool

The firmware's memory map has usable RAM below 4 GiB at
`0x00100000-0x7e36dfff`. The pool is reserved inside it:

```
memmap=64M$0x70000000 iomem=relaxed
```

and `nosd-th`'s compiled-in base is the same address.

## Port map

Panel port N is `swpN`. Logical ports, lanes and polarities are in
`config/asic.conf`; [build](build.md) says where they come from. Panel ports 1
to 4 were linked at 100G with optics and RS-FEC.

## Environmentals

There is no platform HAL for this board. Fans stay at the CPLD's power-on
duty, about 7,800 rpm, and nothing reads temperatures or drives LEDs. The chip
sat at 50 C under the vendor OS with the same fan speed.
