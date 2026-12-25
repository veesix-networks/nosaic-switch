// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct {
	name, body, link string
	mode             int64
	kind             byte
}

func tarOf(t *testing.T, gz bool, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w = tar.NewWriter(&buf)
	var z *gzip.Writer
	if gz {
		z = gzip.NewWriter(&buf)
		w = tar.NewWriter(z)
	}
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.kind, Linkname: e.link, Size: int64(len(e.body))}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(e.body))
	}
	w.Close()
	if z != nil {
		z.Close()
	}
	return buf.Bytes()
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// image writes an OCI layout archive of the layers given and returns
// its path. tamper, when set, is applied to the last layer's bytes after
// its digest was taken.
func image(t *testing.T, arch string, tamper func([]byte) []byte, layers ...[]byte) string {
	t.Helper()
	blobs := map[string][]byte{}
	put := func(b []byte) string { d := digest(b); blobs[d] = b; return d }
	cfg := map[string]any{"architecture": arch, "config": map[string]any{"Entrypoint": []string{"/bin/app"}, "Env": []string{"A=1"}}}
	cfgJSON, _ := json.Marshal(cfg)
	m := map[string]any{"config": map[string]string{"digest": put(cfgJSON)}}
	var ls []map[string]string
	for i, l := range layers {
		d := put(l)
		if tamper != nil && i == len(layers)-1 {
			blobs[d] = tamper(l)
		}
		ls = append(ls, map[string]string{"digest": d})
	}
	m["layers"] = ls
	mJSON, _ := json.Marshal(m)
	idx, _ := json.Marshal(map[string]any{"manifests": []map[string]string{{"digest": put(mJSON)}}})

	entries := []entry{{name: "index.json", body: string(idx)}}
	for d, b := range blobs {
		entries = append(entries, entry{name: "blobs/sha256/" + strings.TrimPrefix(d, "sha256:"), body: string(b)})
	}
	path := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(path, tarOf(t, false, entries...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUnpackAppliesLayersInOrderWithWhiteouts(t *testing.T) {
	l1 := tarOf(t, true, entry{name: "bin/app", body: "one", mode: 0o755}, entry{name: "etc/old", body: "x"},
		entry{name: "var/a", body: "a"}, entry{name: "var/b", body: "b"})
	l2 := tarOf(t, false, entry{name: "bin/app", body: "two", mode: 0o755}, entry{name: "etc/.wh.old"},
		entry{name: "var/.wh..wh..opq"}, entry{name: "var/c", body: "c"})
	root := filepath.Join(t.TempDir(), "rootfs")
	cfg, err := Unpack(image(t, runtime.GOARCH, nil, l1, l2), root)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "bin/app")); string(b) != "two" {
		t.Fatalf("bin/app = %q, want the later layer's", b)
	}
	for _, gone := range []string{"etc/old", "var/a", "var/b"} {
		if _, err := os.Stat(filepath.Join(root, gone)); err == nil {
			t.Fatalf("%s survived its whiteout", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "var/c")); err != nil {
		t.Fatal("var/c, added beside an opaque whiteout, is missing")
	}
	if len(cfg.Config.Entrypoint) != 1 || cfg.Config.Entrypoint[0] != "/bin/app" {
		t.Fatalf("entrypoint = %v", cfg.Config.Entrypoint)
	}
}

func TestUnpackRefusesABlobThatDoesNotHashToItsName(t *testing.T) {
	l := tarOf(t, false, entry{name: "bin/app", body: "honest"})
	flip := func(b []byte) []byte { c := append([]byte(nil), b...); c[len(c)/2] ^= 1; return c }
	_, err := Unpack(image(t, runtime.GOARCH, flip, l), filepath.Join(t.TempDir(), "rootfs"))
	if err == nil || !strings.Contains(err.Error(), "damaged or was altered") {
		t.Fatalf("err = %v, want the digest refusal", err)
	}
}

func TestUnpackRefusesAnotherArchitecture(t *testing.T) {
	l := tarOf(t, false, entry{name: "bin/app", body: "x"})
	_, err := Unpack(image(t, "not-"+runtime.GOARCH, nil, l), filepath.Join(t.TempDir(), "rootfs"))
	if err == nil || !strings.Contains(err.Error(), "this switch is") {
		t.Fatalf("err = %v, want the architecture refusal", err)
	}
}

func TestALayerCannotWriteOutsideItsRootThroughASymlink(t *testing.T) {
	outside := t.TempDir()
	base := t.TempDir()
	root := filepath.Join(base, "rootfs")
	l := tarOf(t, false,
		entry{name: "abs", kind: tar.TypeSymlink, link: outside},
		entry{name: "abs/planted", body: "x"},
		entry{name: "rel", kind: tar.TypeSymlink, link: "../../../../../../.." + outside},
		entry{name: "rel/planted2", body: "x"},
		entry{name: "../../escape", body: "x"})
	if _, err := Unpack(image(t, runtime.GOARCH, nil, l), root); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("the layer wrote %v outside its root", entries)
	}
	if _, err := os.Stat(filepath.Join(base, "escape")); err == nil {
		t.Fatal("a ../ entry escaped the root")
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err != nil {
		t.Fatal("a ../ entry was not kept inside the root")
	}
}

func TestUnpackDropsSetuidBits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "rootfs")
	l := tarOf(t, false, entry{name: "bin/su", body: "x", mode: 0o4755})
	if _, err := Unpack(image(t, runtime.GOARCH, nil, l), root); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "bin/su"))
	if err != nil || fi.Mode()&os.ModeSetuid != 0 || fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755 with no setuid", fi.Mode())
	}
}

func good() *Manifest {
	m := &Manifest{Name: "agent", Version: "1", Command: []string{"/bin/app"}}
	m.Limits.Memory = "64M"
	return m
}

func TestManifestIsDenyByDefaultAndNeedsAMemoryLimit(t *testing.T) {
	m := good()
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	if m.Grants.Network != "none" || m.Limits.Pids != 128 || len(m.Grants.Sockets) != 0 {
		t.Fatalf("defaults = network %q pids %d", m.Grants.Network, m.Limits.Pids)
	}
	for why, break_ := range map[string]func(*Manifest){
		"no memory limit":     func(m *Manifest) { m.Limits.Memory = "" },
		"a tiny memory limit": func(m *Manifest) { m.Limits.Memory = "1M" },
		"a bad name":          func(m *Manifest) { m.Name = "../etc" },
		"an unknown network":  func(m *Manifest) { m.Grants.Network = "bridge" },
		"a relative socket":   func(m *Manifest) { m.Grants.Sockets = []string{"run/x.sock"} },
		"a socket with a space": func(m *Manifest) {
			m.Grants.Sockets = []string{"/run/x.sock none bind 0 0\nlxc.cap.keep = sys_admin"}
		},
		"a socket with ..":   func(m *Manifest) { m.Grants.Sockets = []string{"/run/../etc/shadow"} },
		"an env with a line": func(m *Manifest) { m.Env = []string{"A=1\nlxc.cap.keep = sys_admin"} },
		"a tiny storage":     func(m *Manifest) { m.Limits.Storage = "4K" },
	} {
		m := good()
		break_(m)
		if err := m.Check(); err == nil {
			t.Errorf("a manifest with %s was accepted", why)
		}
	}
}

func TestConfigGrantsOnlyWhatTheManifestNames(t *testing.T) {
	m := good()
	m.Check()
	cfg := Config(m, "/r", "")
	for _, want := range []string{
		"lxc.rootfs.options = ro", "lxc.net.0.type = empty", "lxc.cap.keep = none", "lxc.no_new_privs = 1",
		"lxc.seccomp.profile = " + seccompProfile, "lxc.cgroup2.memory.max = 67108864",
		"lxc.cgroup2.pids.max = 128", "lxc.cgroup.dir.container = nosaic-apps/agent",
	} {
		if !strings.Contains(cfg, want+"\n") {
			t.Errorf("config lacks %q", want)
		}
	}
	for _, absent := range []string{"bind", "cpu.max", "lxc.net.0.type = none", " data "} {
		if strings.Contains(cfg, absent) {
			t.Errorf("config of a manifest that asked for nothing holds %q", absent)
		}
	}

	m.Grants.Network = "host"
	m.Grants.Sockets = []string{"/run/nosd-sub.sock"}
	m.Limits.CPUPercent = 50
	m.Limits.Storage = "8M"
	cfg = Config(m, "/r", "/run/nosaic-apps/agent/data")
	for _, want := range []string{
		"lxc.net.0.type = none", "lxc.cgroup2.cpu.max = 50000 100000",
		"lxc.mount.entry = /run/nosd-sub.sock run/nosd-sub.sock none bind,create=file 0 0",
		"lxc.mount.entry = /run/nosaic-apps/agent/data data none bind,nosuid,nodev 0 0",
	} {
		if !strings.Contains(cfg, want+"\n") {
			t.Errorf("config lacks %q", want)
		}
	}
	m.Grants.Network = "vrf:mgmt"
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	cfg = Config(m, "/r", "")
	if !strings.Contains(cfg, "lxc.net.0.type = none\n") ||
		!strings.Contains(cfg, " app bind-vrf agent mgmt\n") {
		t.Errorf("a VRF grant is not the switch's namespace with the binding hook:\n%s", cfg)
	}
	for _, bad := range []string{"vrf:", "vrf:a b", "vrf:mgmt\nlxc.cap.keep = sys_admin", "vrf:../x", "bridge"} {
		m.Grants.Network = bad
		if err := m.Check(); err == nil {
			t.Errorf("network %q was accepted", bad)
		}
	}
	m.Grants.Network = "host"
	cfg = Config(m, "/r", "/run/nosaic-apps/agent/data")
	if strings.Contains(cfg, "bind-vrf") {
		t.Error("a host grant binds to a VRF")
	}
	// The run tmpfs is mounted before a socket is bound into it.
	if strings.Index(cfg, "tmpfs run tmpfs") > strings.Index(cfg, "run/nosd-sub.sock") {
		t.Error("the granted socket is bound before /run is mounted, and would be hidden by it")
	}
}

func TestInstallUpdateAndTheVersionsKept(t *testing.T) {
	t.Setenv("NOSAIC_APPS", t.TempDir())
	l := tarOf(t, false, entry{name: "bin/app", body: "x", mode: 0o755})
	img := image(t, runtime.GOARCH, nil, l)
	write := func(version string) string {
		p := filepath.Join(t.TempDir(), "m.yml")
		os.WriteFile(p, []byte("name: agent\nversion: \""+version+"\"\nlimits:\n  memory: 64M\n"), 0o600)
		return p
	}
	m, err := Install(write("1"), img)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Command) != 1 || m.Command[0] != "/bin/app" || m.Env[0] != "A=1" {
		t.Fatalf("command %v env %v, want the image's", m.Command, m.Env)
	}
	if Requested("agent") != "idle" {
		t.Fatal("a fresh install is not idle")
	}
	if _, err := Install(write("1"), img); err == nil {
		t.Fatal("a second install of the same name was accepted")
	}
	first := pointsAt("agent", "current")
	// The places the runtime mounts on exist in the read-only root.
	for _, mp := range []string{"proc", "dev", "tmp", "run", "data"} {
		if _, err := os.Stat(filepath.Join(version("agent", "current"), "rootfs", mp)); err != nil {
			t.Errorf("mount point %s was not made", mp)
		}
	}

	_, second, err := Stage(write("2"), img)
	if err != nil {
		t.Fatal(err)
	}
	_, third, err := Stage(write("3"), img)
	if err != nil {
		t.Fatal(err)
	}
	point("agent", "previous", first)
	point("agent", "current", third)
	prune("agent")
	if _, err := os.Stat(filepath.Join(dir("agent"), "versions", second)); err == nil {
		t.Fatal("a version neither current nor previous was kept")
	}
	if m, _ := load("agent"); m.Version != "3" {
		t.Fatalf("current is version %s, want 3", m.Version)
	}
	if got := Names(); len(got) != 1 || got[0] != "agent" {
		t.Fatalf("names = %v", got)
	}

	if _, err := os.ReadFile(write("x")); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.yml")
	os.WriteFile(bad, []byte("name: agent\nlimits:\n  memory: 64M\nprivileged: true\n"), 0o600)
	if _, _, err := Stage(bad, img); err == nil {
		t.Fatal("a manifest with an unknown key was accepted")
	}
}

func TestTheLogIsKeptToTwoFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	l, err := openLog(path)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for i := 0; i < 40; i++ {
		l.Write(chunk)
	}
	l.Close()
	a, _ := os.Stat(path)
	b, err := os.Stat(path + ".1")
	if err != nil || a.Size() > logMax || b.Size() > logMax {
		t.Fatalf("log %d and log.1 %v: each must stay under %d", a.Size(), b, logMax)
	}
}
