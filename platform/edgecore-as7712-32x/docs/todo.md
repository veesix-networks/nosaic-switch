# Edgecore AS7712-32X: what is left

## What stops it working

- **No install to disk.** The `onie-sfx` installer has not been run against
  this board's UEFI layout.

## What does not

- No glean: a packet routed to a directly attached host the kernel has not
  resolved yet is dropped, where a router would ask for the neighbour. The host
  is programmed about two seconds after the kernel resolves it.
- A soft reboot needs `reboot=acpi`: the PCI reset method hangs at
  "machine restart".
- No platform HAL: fans, temperatures, PSUs, transceivers, LEDs. The fan CPLD
  (0x66 behind mux 0x76 channel 0 on the I801 bus) holds full speed until its
  watchdog (register 0x33) is cleared; duty is register 0x11, sixteenths.
- `l3_alpm_enable=2` with ALPM not compiled into the SDK.
- Ports 5 to 32 have not had a cable in them.
