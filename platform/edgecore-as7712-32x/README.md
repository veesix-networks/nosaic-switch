# Edgecore AS7712-32X

32x 100GbE QSFP28 data-center switch built on a Broadcom BCM56960 (Tomahawk)
and an Intel Atom C2538 (x86_64) CPU.

| Field | Value |
|---|---|
| Status | `bringup` |
| ONIE platform | `x86_64-accton_as7712_32x-r0` |
| Architecture | `x86_64` (Intel Atom C2538, 4 cores, 16 GiB) |
| ASIC | `th` (BCM56960 `14e4:b960` rev `12`) |
| Bootloader | `onie-sfx` (UEFI + GPT + GRUB2); only the RAM boot has been run |
| Console | `ttyS1` at `115200` 8N1 |

What has been demonstrated: NOSaic boots from RAM, the chip initialises
through the SDK, four cabled ports link at 100G, and the chip routes between
them, including for a subscriber terminated by a hosted application.
What has not: an install to disk, and a second start of the datapath on a chip
an earlier instance left running.

## Pages

- [install](docs/install.md): booting NOSaic from RAM through ONIE, with nothing written to disk
- [build](docs/build.md): building the image, and where `asic.conf` comes from
- [hardware](docs/hardware.md): PCI, the iProc bridge, the memory map, the port map
- [todo](docs/todo.md): what stops it working, and what does not
- [a hosted application terminating subscribers](docs/hosted-bng.md): what was run on this board, with its output
