# Hosted applications

A NOSaic switch can run applications that are not part of NOSaic: a telemetry
agent, an SDN agent, a BNG user-plane agent. An application arrives as an OCI
image, is installed beside the operating system and survives its upgrades, and
runs in an LXC container with hard limits and only what it was granted.

The vocabulary is TR-157's software module management, which CPE vendors ship
and operators already know, without its management protocols. The *execution
environment* is the switch's capacity to host. A *deployment unit* is an
installed image with its manifest. An *execution unit* is the running instance.

## The rules

- **Deny by default.** An application has no network, no device, no Linux
  capability and no socket of the switch unless its manifest names it.
- **A memory limit is required.** An application with none can take the switch
  down, so its manifest is refused.
- **Every application together has a ceiling.** The pool is a quarter of the
  machine's memory until `nosaic app pool` sets it, and no set of manifests adds
  up to more.
- **An application cannot change what it runs.** Its root filesystem is
  read-only, so what runs is what was verified at install.
- **An application cannot fill the switch's disk.** It keeps nothing unless its
  manifest sizes a `/data`, which is a file of exactly that size holding its own
  filesystem. Its log is kept to two files of a megabyte.

## The manifest

```yaml
name: telemetry                 # lower case letters, digits, hyphens
version: "1.4"
command: ["/usr/bin/agent", "--listen", ":9000"]   # else the image's entrypoint
env: ["LOG_LEVEL=info"]
limits:
  memory: 128M                  # required
  cpu-percent: 50               # of one CPU; absent is no quota
  pids: 128                     # tasks; 128 when absent
  storage: 16M                  # /data, kept across restarts, updates and
                                # OS upgrades; absent is none
grants:
  network: vrf:mgmt             # none, vrf:<name> or host; see below
  sockets: [/run/nosd.sock]     # unix sockets of the switch, at the same path
```

### The network grant

| Grant | What the application has |
|---|---|
| `none` (the default) | its own network namespace with loopback and nothing else |
| `vrf:<name>` | the switch's network, with every socket it opens bound to that VRF |
| `host` | the switch's network in its default VRF: the front panel's routing table |

`vrf:mgmt` is the one a control-plane agent wants. On a NOSaic switch the
management port is in a VRF of its own ([vrf.md](vrf.md)), and a process in the
switch's network does not use that VRF's routes for what it sends: with `host`,
an agent's connection to its controller leaves by the front panel's table or not
at all. With `vrf:mgmt` it leaves by the management port, and the application
cannot send through the front panel. This is what `ip vrf exec` does, applied to
the application's control group before its first process runs, and the
application has no capability with which to undo it. A VRF the switch does not
have is a start refused by name, and tried again.

An unknown key is an error. A misspelled grant is otherwise a grant that never
takes effect, or one that was meant to be refused and was not read.

## The commands

```sh
nosaic app env                               # can this switch host, and with what
nosaic app install telemetry.yml image.tar   # installs idle
nosaic app start telemetry                   # runs it, now and at every boot
nosaic app list
nosaic app logs telemetry
nosaic app update telemetry-1.5.yml image-1.5.tar
nosaic app rollback telemetry
nosaic app stop telemetry                    # stops it, and leaves it stopped at boot
nosaic app uninstall telemetry               # removes it and its storage
nosaic app pool 512M                         # the ceiling for every application
```

`image.tar` is an OCI image layout archive. `docker save` writes one, as does
`skopeo copy docker://... oci-archive:image.tar`. An archive holding an image
for several architectures installs the switch's own. With no container tooling
at all, `nosaic app pack <dir> image.tar <arch> <command>...` makes one from a
root filesystem.

`start` reports success once the application has stayed up for two seconds, and
otherwise says why it did not, with the last line it printed.

`update` unpacks the new version beside the running one, stops the old, and
starts the new. If the new one does not start, the old one is put back and
started, and the command says so. The version before an update is kept for
`rollback`; anything older is removed.

`list` shows what was asked of each application (`REQUESTED`), what it is doing
(`STATE`: Idle, Starting, Active, Stopping or Backoff), its memory against its
limit, and how often it has been restarted.

## What happens when

- **The switch boots:** every application last asked to be active is started.
- **An application exits:** it is started again at once. One that exits within
  ten seconds of starting is failing: it is started again after one second,
  then two, doubling to a minute, so an application that dies in a loop does not
  cost the switch a CPU. `list` shows it in Backoff with the reason.
- **An application reaches its memory limit:** the kernel ends it, and it is
  restarted as above. Nothing outside its container is touched.
- **A granted socket does not exist yet:** the start is refused and tried
  again. An application that needs the datapath's socket therefore starts when
  the datapath has made it.
- **The server of a granted socket restarts:** it makes its socket again, and
  the application still holds the old one, which nobody listens on. The
  application is started again at once so that it holds the new one. `list`
  counts it as a restart and gives the socket as the reason.
- **NOSaic is upgraded or rolled back:** applications, their storage and what
  was asked of them are on the data partition, which neither touches.

## What an application is confined by

| | |
|---|---|
| Runtime | LXC 6, started by `nosaic app supervise` (the `apps` service) |
| Filesystem | its image, read-only; `tmpfs` at `/tmp` and `/run`; `/data` if sized |
| Processes | its own PID namespace, with LXC's init as process 1 |
| Network | its own namespace with loopback, unless granted a VRF or `host` |
| Privilege | no capabilities, `no_new_privs`, setuid bits dropped at install |
| System calls | LXC's stock seccomp profile (no `kexec_load`, module loading, `open_by_handle_at`) |
| Resources | cgroup v2: `memory.max`, `memory.swap.max` 0, `pids.max`, `cpu.max` |
| Integrity | every blob of the image verified against its SHA-256 digest at install |

## What is not here yet

- **Image signatures.** The digest check proves an image is the one its index
  names, not who made it. Install only images you built or trust.
- **Pulling from a registry.** An image is installed from a file on the switch.
- **A network of its own with a route out.** An application is on loopback
  alone, or in the switch's network bound to a VRF. An interface and addresses
  of its own, routed or bridged, are not offered.
- **User namespaces.** An application's root is root in a container with no
  capabilities, not an unprivileged user outside it.
- **The management API and gNMI.** Applications are managed from the CLI.
- **Boards without the Go CLI** (32-bit big-endian PowerPC) and images built
  without the `lxc` package: `nosaic app env` reports hosting as not supported.

## Proving it

`make app-test` builds an application from NOSaic's own busybox package and
runs the whole lifecycle on the virtual board under QEMU, across a reboot:
`boot/virt/apptest.py` holds the checks. `go test ./internal/appenv/` covers
image unpacking (whiteouts, a layer that tries to write outside its root, a blob
that does not match its digest), manifest validation and the generated LXC
configuration.
