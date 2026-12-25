# Building NOSaic for the Edgecore AS7712-32X

```sh
make toolchain ARCH=x86_64
make packages ARCH=x86_64 PROFILE=minimal
make pkg PKG=openbcm ARCH=x86_64
make pkg PKG=nosd-th ARCH=x86_64
make netboot BOARD=edgecore-as7712-32x
```

The last step writes `out/images/edgecore-as7712-32x/vmlinuz` and
`initramfs.cpio.gz`, which [install](install.md) boots from RAM.

## The datapath

`nosd-th` is the Tomahawk datapath, `datapath/th/`. It began as a copy of the
Trident2+ one; what differs is in [hardware](hardware.md): the register window
is behind an iProc bridge in a different BAR, and the device needs its memory
decode turned on. The daemon is not stripped, so a stack printed by
`kill -USR2` can be resolved with `addr2line` against the same binary.

## Where asic.conf comes from

`config/asic.conf` is this board's published SONiC configuration: the SDK
properties, port map, lane maps and polarities of
`device/accton/x86_64-accton_as7712_32x-r0/Accton-AS7712-32X/th-as7712-32x100G.config.bcm`
in sonic-buildimage, with two additions:

- `polled_irq_mode=1`, as on every board whose datapath has not had its
  interrupt path proven;
- one `tap_swp<N>=<logical port>:<1000+N>:1500` per front-panel port, where the
  logical port is the one whose `portmap_` entry starts at the first lane of
  panel port N in the same directory's `port_config.ini`.

Nothing in it was read off the switch's vendor software, so unlike the Arista
boards there is no `portmap.conf` to generate.

`l3_alpm_enable=2` is carried over from SONiC and the SDK reports ALPM as not
compiled in. Its effect here has not been looked at.
