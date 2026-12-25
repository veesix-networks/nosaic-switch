// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A VRF as a network grant.
//
// The problem: a control-plane agent has to reach its controller over
// the management network, and on a NOSaic switch the management port is
// in a VRF of its own (docs/vrf.md). A process in the switch's network
// namespace does not use that VRF's routes for what it sends: its
// connection leaves by the front panel's table, or not at all. So
// `network: host` does not give an application the management network,
// which is the one most applications are hosted to use.
//
// `network: vrf:<name>` does. The application shares the switch's
// network namespace, and a six-instruction BPF program on its cgroup
// binds every socket it creates to the VRF device, which is what
// `ip vrf exec` does (iproute2, ip/ipvrf.c) and what busybox's ip cannot.
// Nothing is addressed and no interface is made. The application cannot
// undo it: changing a socket's device needs CAP_NET_RAW, and it has no
// capability. So an application granted the management VRF reaches the
// management network and cannot send through the front panel.

var vrfRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// vrfOf is the VRF a network grant names, "" for none or host.
func vrfOf(network string) string {
	name, ok := strings.CutPrefix(network, "vrf:")
	if !ok {
		return ""
	}
	return name
}

// vrfIndex is the interface index of a VRF device, refusing a name that
// is some other kind of interface: binding an application to a port
// would be a different grant from the one that was asked for.
func vrfIndex(name string) (int, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return 0, fmt.Errorf("VRF %s does not exist on this switch", name)
	}
	kind, err := linkKind(ifc.Index)
	if err != nil {
		return 0, fmt.Errorf("asking the kernel what %s is: %w", name, err)
	}
	if kind != "vrf" {
		return 0, fmt.Errorf("%s is an interface and not a VRF", name)
	}
	return ifc.Index, nil
}

// linkKind is what the kernel says a link is (IFLA_INFO_KIND: "vrf",
// "bridge", "veth"), "" for a physical device. sysfs does not say it.
func linkKind(index int) (string, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return "", err
	}
	defer unix.Close(fd)
	req := make([]byte, unix.SizeofNlMsghdr+unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(req[0:], uint32(len(req)))
	binary.NativeEndian.PutUint16(req[4:], unix.RTM_GETLINK)
	binary.NativeEndian.PutUint16(req[6:], unix.NLM_F_REQUEST)
	binary.NativeEndian.PutUint32(req[unix.SizeofNlMsghdr+4:], uint32(index))
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return "", err
	}
	buf := make([]byte, 16384)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	if err != nil {
		return "", err
	}
	msgs, err := syscall.ParseNetlinkMessage(buf[:n])
	if err != nil {
		return "", err
	}
	for _, m := range msgs {
		if m.Header.Type != unix.RTM_NEWLINK || len(m.Data) < unix.SizeofIfInfomsg {
			continue
		}
		for _, a := range attrs(m.Data[unix.SizeofIfInfomsg:]) {
			if a.kind != unix.IFLA_LINKINFO {
				continue
			}
			for _, i := range attrs(a.value) {
				if i.kind == unix.IFLA_INFO_KIND {
					return strings.TrimRight(string(i.value), "\x00"), nil
				}
			}
		}
	}
	return "", nil
}

type attr struct {
	kind  uint16
	value []byte
}

// attrs splits a run of netlink attributes.
func attrs(b []byte) []attr {
	var out []attr
	for len(b) >= 4 {
		l := int(binary.NativeEndian.Uint16(b[0:]))
		if l < 4 || l > len(b) {
			break
		}
		out = append(out, attr{kind: binary.NativeEndian.Uint16(b[2:]) &^ unix.NLA_F_NESTED, value: b[4:l]})
		b = b[min((l+3)&^3, len(b)):]
	}
	return out
}

// insn is one eBPF instruction (linux/bpf.h, struct bpf_insn).
type insn struct {
	code uint8
	regs uint8 // source register in the high four bits, destination in the low
	off  int16
	imm  int32
}

// BindVRF attaches to a unit's cgroup the program that binds each new
// socket to the VRF. It runs as LXC's start-host hook: after the
// unit's cgroup exists and before its first process runs, so no socket
// of the application predates it. A failure fails the hook and the
// start with it: the application never runs unbound.
func BindVRF(unit, vrf string) error {
	if !nameRE.MatchString(unit) || !vrfRE.MatchString(vrf) {
		return fmt.Errorf("bind-vrf %q %q", unit, vrf)
	}
	idx, err := vrfIndex(vrf)
	if err != nil {
		return err
	}
	// r1 is the socket (struct bpf_sock), whose first field is
	// bound_dev_if. Returning 1 lets the socket be created.
	prog := []insn{
		{code: 0xb7, regs: 0x03, imm: int32(idx)}, // r3 = ifindex
		{code: 0x63, regs: 0x31},                  // *(u32 *)(r1 + 0) = r3
		{code: 0xb7, regs: 0x00, imm: 1},          // r0 = 1
		{code: 0x95},                              // exit
	}
	license := []byte("GPL\x00")
	logbuf := make([]byte, 4096)
	load := struct {
		progType    uint32
		insnCnt     uint32
		insns       uint64
		license     uint64
		logLevel    uint32
		logSize     uint32
		logBuf      uint64
		kernVersion uint32
		progFlags   uint32
		progName    [16]byte
		ifindex     uint32
		expected    uint32
	}{
		progType: unix.BPF_PROG_TYPE_CGROUP_SOCK,
		insnCnt:  uint32(len(prog)),
		insns:    uint64(uintptr(unsafe.Pointer(&prog[0]))),
		license:  uint64(uintptr(unsafe.Pointer(&license[0]))),
		logLevel: 1,
		logSize:  uint32(len(logbuf)),
		logBuf:   uint64(uintptr(unsafe.Pointer(&logbuf[0]))),
		expected: unix.BPF_CGROUP_INET_SOCK_CREATE,
	}
	copy(load.progName[:], "nosaic_vrf")
	fd, _, errno := unix.Syscall(unix.SYS_BPF, unix.BPF_PROG_LOAD, uintptr(unsafe.Pointer(&load)), unsafe.Sizeof(load))
	if errno != 0 {
		return fmt.Errorf("loading the VRF program: %v: %s", errno, strings.TrimRight(string(logbuf), "\x00\n"))
	}
	defer unix.Close(int(fd))

	cg, err := os.Open(filepath.Join(cgroupRoot, pool, unit))
	if err != nil {
		return fmt.Errorf("the unit's cgroup: %w", err)
	}
	defer cg.Close()
	attach := struct {
		targetFd    uint32
		attachBpfFd uint32
		attachType  uint32
		attachFlags uint32
	}{
		targetFd:    uint32(cg.Fd()),
		attachBpfFd: uint32(fd),
		attachType:  unix.BPF_CGROUP_INET_SOCK_CREATE,
	}
	if _, _, errno := unix.Syscall(unix.SYS_BPF, unix.BPF_PROG_ATTACH, uintptr(unsafe.Pointer(&attach)), unsafe.Sizeof(attach)); errno != 0 {
		return fmt.Errorf("attaching the VRF program to %s: %v", unit, errno)
	}
	return nil
}
