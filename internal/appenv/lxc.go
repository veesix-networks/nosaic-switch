// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// LXC is the runtime: this file turns a manifest into one LXC
// configuration and runs it with lxc-execute, whose own small init is
// the container's first process. That init reaps, forwards the stop
// signal and exits with the application's status, which an application
// run as process 1 itself would have to do and usually does not.

const seccompProfile = "/usr/share/lxc/config/common.seccomp"

// Config is the LXC configuration of one unit. Every line is here for
// a reason the manifest or the deny-by-default rule gives; there is no
// included distribution default.
func Config(m *Manifest, rootfs, dataDir string) string {
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%s = %s\n", k, v) }

	line("lxc.uts.name", m.Name)
	line("lxc.rootfs.path", "dir:"+rootfs)
	// Read-only: an application cannot change its own image, so what
	// runs is what was verified at install.
	line("lxc.rootfs.options", "ro")

	switch vrf := vrfOf(m.Grants.Network); {
	case vrf != "":
		// The switch's namespace, and before the first process runs
		// every socket the unit will make is bound to the VRF. A hook
		// that fails stops the start.
		line("lxc.net.0.type", "none")
		// Version 1: LXC describes the hook in the environment. At
		// version 0 it appends the container's name, a section and
		// the hook's type to the command line, which is not what
		// bind-vrf takes.
		line("lxc.hook.version", "1")
		line("lxc.hook.start-host", self()+" app bind-vrf "+m.Name+" "+vrf)
	case m.Grants.Network == "host":
		line("lxc.net.0.type", "none")
	default:
		line("lxc.net.0.type", "empty")
	}

	mem, _ := parseSize("limits.memory", m.Limits.Memory)
	line("lxc.cgroup.dir.container", pool+"/"+m.Name)
	line("lxc.cgroup.dir.monitor", pool+".monitor/"+m.Name)
	line("lxc.cgroup2.memory.max", strconv.FormatInt(mem, 10))
	line("lxc.cgroup2.memory.swap.max", "0")
	line("lxc.cgroup2.pids.max", strconv.Itoa(m.Limits.Pids))
	if m.Limits.CPUPercent > 0 {
		line("lxc.cgroup2.cpu.max", fmt.Sprintf("%d 100000", m.Limits.CPUPercent*1000))
	}

	// No capability, no way to gain one, and the system calls that
	// reach the kernel itself (kexec, modules, open_by_handle_at)
	// refused by LXC's stock profile.
	line("lxc.cap.keep", "none")
	line("lxc.no_new_privs", "1")
	line("lxc.seccomp.profile", seccompProfile)

	line("lxc.autodev", "1")
	line("lxc.tty.max", "0")
	line("lxc.pty.max", "0")
	line("lxc.console.path", "none")
	line("lxc.signal.halt", "SIGTERM")
	line("lxc.mount.auto", "proc:mixed")
	line("lxc.mount.entry", "tmpfs tmp tmpfs rw,nosuid,nodev,size=16m 0 0")
	line("lxc.mount.entry", "tmpfs run tmpfs rw,nosuid,nodev,noexec,size=1m 0 0")
	if dataDir != "" {
		line("lxc.mount.entry", dataDir+" data none bind,nosuid,nodev 0 0")
	}
	// What the manifest was granted of the switch, and nothing else.
	for _, s := range m.Grants.Sockets {
		line("lxc.mount.entry", s+" "+strings.TrimPrefix(s, "/")+" none bind,create=file 0 0")
	}
	for _, e := range m.Env {
		line("lxc.environment", e)
	}
	return b.String()
}

// self is this program, for the hook LXC runs on the unit's behalf.
func self() string {
	if p, err := os.Executable(); err == nil {
		return p
	}
	return "/usr/bin/nosaic"
}

// Environment is what this switch can host with.
type Environment struct {
	Controllers []string
	PoolMemory  int64
	Missing     []string
	Runtime     string
}

// PoolMemory is the memory every application together may use: the
// operator's setting (`nosaic app pool`), or a quarter of the machine.
func PoolMemory() int64 {
	if b, err := os.ReadFile(filepath.Join(Root(), "pool")); err == nil {
		if n, err := parseSize("pool", strings.TrimSpace(string(b))); err == nil {
			return n
		}
	}
	var si unix.Sysinfo_t
	if unix.Sysinfo(&si) != nil {
		return 0
	}
	return int64(si.Totalram) * int64(si.Unit) / 4
}

// SetPool records the pool's size; the supervisor applies it at once.
func SetPool(size string) error {
	if _, err := parseSize("pool", size); err != nil {
		return err
	}
	if err := os.MkdirAll(Root(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(Root(), "pool"), []byte(size+"\n"), 0o600)
}

// Prepare mounts cgroup v2 if nothing has, makes the pool and caps it.
// Each unit's own limits are LXC's to write; the pool is above them, so
// no set of manifests adds up to more than the operator set aside.
func Prepare() (*Environment, error) {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		os.MkdirAll(cgroupRoot, 0o755)
		if err := unix.Mount("none", cgroupRoot, "cgroup2", 0, ""); err != nil {
			return nil, fmt.Errorf("mounting cgroup v2 at %s: %w", cgroupRoot, err)
		}
	}
	have, _ := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
	env := &Environment{Controllers: strings.Fields(string(have))}
	for _, want := range []string{"memory", "cpu", "pids"} {
		found := false
		for _, c := range env.Controllers {
			found = found || c == want
		}
		if !found {
			env.Missing = append(env.Missing, want)
			continue
		}
		os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte("+"+want), 0o644)
	}
	if path, err := exec.LookPath("lxc-execute"); err == nil {
		env.Runtime = path
	} else {
		env.Missing = append(env.Missing, "lxc")
	}
	p := filepath.Join(cgroupRoot, pool)
	if err := os.MkdirAll(p, 0o755); err != nil {
		return nil, err
	}
	for _, c := range []string{"memory", "cpu", "pids"} {
		os.WriteFile(filepath.Join(p, "cgroup.subtree_control"), []byte("+"+c), 0o644)
	}
	if env.PoolMemory = PoolMemory(); env.PoolMemory > 0 {
		os.WriteFile(filepath.Join(p, "memory.max"), []byte(strconv.FormatInt(env.PoolMemory, 10)), 0o644)
	}
	return env, nil
}

// mountData gives a unit its /data: a file of exactly the size the
// manifest asked for, holding its own filesystem, so the application
// can fill what it was given and not one block of the partition the
// switch keeps its configuration on. Returns "" for a unit with none.
func mountData(m *Manifest) (string, error) {
	if m.Limits.Storage == "" {
		return "", nil
	}
	want, _ := parseSize("limits.storage", m.Limits.Storage)
	img := filepath.Join(dir(m.Name), "data.img")
	fi, err := os.Stat(img)
	switch {
	case err == nil && fi.Size() != want:
		return "", fmt.Errorf("its storage is %dM and the manifest now asks for %s: storage is not resized, "+
			"uninstall it to start with an empty one", fi.Size()>>20, m.Limits.Storage)
	case err != nil:
		f, err := os.OpenFile(img+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return "", err
		}
		err = f.Truncate(want)
		f.Close()
		if err != nil {
			return "", err
		}
		if out, err := exec.Command("mke2fs", "-q", "-F", img+".new").CombinedOutput(); err != nil {
			os.Remove(img + ".new")
			return "", fmt.Errorf("making its storage: %v: %s", err, strings.TrimSpace(string(out)))
		}
		if err := os.Rename(img+".new", img); err != nil {
			return "", err
		}
	}
	mp := filepath.Join(RunDir, m.Name, "data")
	if err := os.MkdirAll(mp, 0o700); err != nil {
		return "", err
	}
	unmountData(m.Name)
	if out, err := exec.Command("mount", "-o", "loop,nosuid,nodev", img, mp).CombinedOutput(); err != nil {
		return "", fmt.Errorf("mounting its storage: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return mp, nil
}

func unmountData(name string) {
	mp := filepath.Join(RunDir, name, "data")
	for i := 0; i < 4; i++ {
		if unix.Unmount(mp, 0) != nil {
			return
		}
	}
}

// command is lxc-execute for a unit, its configuration written.
func command(m *Manifest, dataDir string) (*exec.Cmd, error) {
	rd := filepath.Join(RunDir, m.Name)
	if err := os.MkdirAll(rd, 0o700); err != nil {
		return nil, err
	}
	rootfs, err := filepath.EvalSymlinks(filepath.Join(version(m.Name, "current"), "rootfs"))
	if err != nil {
		return nil, err
	}
	cfg := filepath.Join(rd, "config")
	if err := os.WriteFile(cfg, []byte(Config(m, rootfs, dataDir)), 0o600); err != nil {
		return nil, err
	}
	args := []string{"-n", m.Name, "-P", RunDir, "-f", cfg, "-o", filepath.Join(rd, "lxc.log"), "-l", "WARN", "--"}
	return exec.Command("lxc-execute", append(args, m.Command...)...), nil
}

// rotating is a unit's log: what it printed, kept to two files of a
// megabyte, because an application that logs without end is the other
// way to fill the data partition.
type rotating struct {
	mu   sync.Mutex
	path string
	f    *os.File
	n    int64
}

const logMax = 1 << 20

func openLog(path string) (*rotating, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	fi, _ := f.Stat()
	return &rotating{path: path, f: f, n: fi.Size()}, nil
}

func (r *rotating) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n+int64(len(p)) > logMax {
		r.f.Close()
		os.Rename(r.path, r.path+".1")
		f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return 0, err
		}
		r.f, r.n = f, 0
	}
	n, err := r.f.Write(p)
	r.n += int64(n)
	return n, err
}

func (r *rotating) Close() { r.mu.Lock(); r.f.Close(); r.mu.Unlock() }

// lastLine is the end of what a unit printed, for an error message.
func lastLine(name string) string {
	b, err := os.ReadFile(filepath.Join(dir(name), "log"))
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	l := lines[len(lines)-1]
	if len(l) > 200 {
		l = l[:200]
	}
	return l
}

func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}
