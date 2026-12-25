// SPDX-License-Identifier: Apache-2.0

// Package appenv is NOSaic's execution environment for hosted
// applications (docs/apps.md).
//
// The problem: somebody who writes a telemetry agent, an SDN agent or a
// BNG user-plane agent for a NOSaic switch had no way to ship it except
// as a recipe built into the image. Here an application arrives as an
// OCI image, is installed beside the OS and outlives its upgrades, and
// runs in an LXC container with hard limits and only what its manifest
// was granted.
//
// The vocabulary is TR-157's software module management, which CPE
// vendors ship and operators know, without its management protocols:
//
//	execution environment  this package on one switch: what it can host
//	                       and the share of the machine set aside for it
//	deployment unit        an installed image and its manifest, with the
//	                       version before it kept for a rollback
//	execution unit         the running instance and the state the
//	                       operator asked of it
//
// Deny by default: an application gets no network, no device, no
// capability and no socket of the switch unless its manifest names it,
// no memory beyond its limit, a root filesystem it cannot write, and no
// storage that survives it unless it asked for a size.
//
// The pieces: oci.go unpacks and verifies an image; this file is the
// store on the data partition; lxc.go writes one LXC configuration per
// unit and runs it; supervise.go is the daemon that starts what was
// asked for at boot, restarts what exits and answers the CLI.
package appenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

// Manifest is what a deployment unit asks for. Every grant is explicit.
type Manifest struct {
	Name    string   `yaml:"name" json:"name"`
	Version string   `yaml:"version" json:"version"`
	Command []string `yaml:"command" json:"command"`
	Env     []string `yaml:"env" json:"env"`
	Limits  struct {
		// Memory is a hard limit, required: "64M", "1G".
		Memory string `yaml:"memory" json:"memory"`
		// CPUPercent of one CPU; 0 is no quota.
		CPUPercent int `yaml:"cpu-percent" json:"cpu-percent"`
		// Pids is the most tasks it may have; 0 takes 128.
		Pids int `yaml:"pids" json:"pids"`
		// Storage is the size of /data, which survives restarts,
		// updates and OS upgrades. Empty is none: the application
		// keeps nothing.
		Storage string `yaml:"storage" json:"storage"`
	} `yaml:"limits" json:"limits"`
	Grants struct {
		// Sockets are unix sockets of the switch made visible at the
		// same path inside: the datapath's contract sockets.
		Sockets []string `yaml:"sockets" json:"sockets"`
		// Network is "none" (a namespace with loopback only),
		// "vrf:<name>" (the switch's network with every socket bound
		// to that VRF: "vrf:mgmt" is the management network, vrf.go)
		// or "host" (the switch's own, in its default VRF).
		Network string `yaml:"network" json:"network"`
	} `yaml:"grants" json:"grants"`
}

const (
	cgroupRoot = "/sys/fs/cgroup"
	pool       = "nosaic-apps"
	// RunDir holds what does not outlive a boot: each unit's LXC
	// configuration and its mounted storage.
	RunDir = "/run/nosaic-apps"
	// ControlSocket is where the supervisor answers the CLI.
	ControlSocket = "/run/nosaic-apps.sock"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

// Root is where deployment units live: the data partition, which an
// upgrade and a rollback of the OS both leave alone.
func Root() string {
	if r := os.Getenv("NOSAIC_APPS"); r != "" {
		return r
	}
	return "/mnt/data/apps"
}

func dir(name string) string { return filepath.Join(Root(), name) }

func parseSize(what, s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("%s is empty", what)
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K', 'k':
		mult, s = 1<<10, s[:len(s)-1]
	case 'M', 'm':
		mult, s = 1<<20, s[:len(s)-1]
	case 'G', 'g':
		mult, s = 1<<30, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s %q is not a size", what, s)
	}
	return n * mult, nil
}

// Check validates a manifest and fills its defaults.
func (m *Manifest) Check() error {
	if !nameRE.MatchString(m.Name) {
		return fmt.Errorf("name %q: lower case letters, digits and hyphens, at most 31", m.Name)
	}
	if m.Limits.Memory == "" {
		return errors.New("limits.memory is required: an application with no memory limit can take the switch down")
	}
	if n, err := parseSize("limits.memory", m.Limits.Memory); err != nil {
		return err
	} else if n < 4<<20 {
		return errors.New("limits.memory is under 4M: nothing starts in that")
	}
	if m.Limits.Storage != "" {
		if n, err := parseSize("limits.storage", m.Limits.Storage); err != nil {
			return err
		} else if n < 1<<20 {
			return errors.New("limits.storage is under 1M")
		}
	}
	if m.Limits.CPUPercent < 0 || m.Limits.CPUPercent > 6400 {
		return errors.New("limits.cpu-percent is a share of one CPU, 0 for no quota")
	}
	if m.Limits.Pids < 0 {
		return errors.New("limits.pids is negative")
	}
	if m.Limits.Pids == 0 {
		m.Limits.Pids = 128
	}
	switch m.Grants.Network {
	case "":
		m.Grants.Network = "none"
	case "none", "host":
	default:
		if vrf := vrfOf(m.Grants.Network); !vrfRE.MatchString(vrf) {
			return fmt.Errorf("grants.network %q: none, host or vrf:<name>", m.Grants.Network)
		}
	}
	for _, s := range m.Grants.Sockets {
		if !filepath.IsAbs(s) || filepath.Clean(s) != s || strings.ContainsAny(s, " \t\n\"'\\") {
			return fmt.Errorf("grants.sockets %q is not a plain absolute path", s)
		}
	}
	for _, e := range m.Env {
		if k, _, ok := strings.Cut(e, "="); !ok || k == "" || strings.ContainsAny(e, "\n") {
			return fmt.Errorf("env %q is not NAME=value", e)
		}
	}
	return nil
}

func readManifest(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := m.Check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

// A unit's directory:
//
//	versions/<id>/rootfs         an unpacked image, never written again
//	versions/<id>/manifest.json  what that version was granted
//	current, previous            symlinks to a version
//	requested                    "active" or "idle": the operator's wish
//	data.img                     /data, when the manifest sized one
//	log, log.1                   what the application printed
//
// current is replaced by rename, so a reader sees one version or the
// other and never a half-written one.

func version(name, which string) string { return filepath.Join(dir(name), which) }

func load(name string) (*Manifest, error) {
	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("name %q", name)
	}
	var m Manifest
	if err := readJSON(filepath.Join(version(name, "current"), "manifest.json"), &m); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s is not installed", name)
		}
		return nil, err
	}
	return &m, nil
}

// unpackVersion puts the image and its manifest under a new version
// directory and returns its id.
func unpackVersion(m *Manifest, archive string) (string, error) {
	d := dir(m.Name)
	if err := os.MkdirAll(filepath.Join(d, "versions"), 0o700); err != nil {
		return "", err
	}
	// Room first: the data partition also holds the switch's saved
	// configuration, and an install that fills it breaks the next
	// `config save`.
	if fi, err := os.Stat(archive); err == nil {
		var st unix.Statfs_t
		if unix.Statfs(d, &st) == nil {
			free := int64(st.Bavail) * int64(st.Bsize)
			if need := 2*fi.Size() + 16<<20; free < need {
				return "", fmt.Errorf("the data partition has %dM free and installing this image needs about %dM",
					free>>20, need>>20)
			}
		}
	}
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	vd := filepath.Join(d, "versions", id)
	if err := os.MkdirAll(vd, 0o700); err != nil {
		return "", err
	}
	cfg, err := Unpack(archive, filepath.Join(vd, "rootfs"))
	if err != nil {
		os.RemoveAll(vd)
		return "", err
	}
	if len(m.Command) == 0 {
		m.Command = append(append([]string{}, cfg.Config.Entrypoint...), cfg.Config.Cmd...)
	}
	if len(m.Command) == 0 {
		os.RemoveAll(vd)
		return "", errors.New("neither the manifest nor the image names a command")
	}
	m.Env = append(append([]string{}, cfg.Config.Env...), m.Env...)
	// The root is mounted read-only, so the places the runtime mounts
	// on exist before it is.
	for _, mp := range []string{"proc", "dev", "tmp", "run", "data", "sys"} {
		p, err := within(filepath.Join(vd, "rootfs"), mp)
		if err != nil {
			os.RemoveAll(vd)
			return "", err
		}
		os.MkdirAll(p, 0o755)
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(vd, "manifest.json"), b, 0o600); err != nil {
		os.RemoveAll(vd)
		return "", err
	}
	return id, nil
}

// point makes which (current or previous) name a version, atomically.
func point(name, which, id string) error {
	tmp := version(name, "."+which)
	os.Remove(tmp)
	if err := os.Symlink(filepath.Join("versions", id), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, version(name, which))
}

func pointsAt(name, which string) string {
	l, err := os.Readlink(version(name, which))
	if err != nil {
		return ""
	}
	return filepath.Base(l)
}

// prune removes every version neither current nor previous names.
func prune(name string) {
	keep := map[string]bool{pointsAt(name, "current"): true, pointsAt(name, "previous"): true}
	entries, _ := os.ReadDir(filepath.Join(dir(name), "versions"))
	for _, e := range entries {
		if !keep[e.Name()] {
			os.RemoveAll(filepath.Join(dir(name), "versions", e.Name()))
		}
	}
}

// Install makes a deployment unit from a manifest and an OCI image
// archive. It is left idle: starting it is the operator's next step. A
// unit of that name already installed is refused; Update replaces one.
func Install(manifestPath, archive string) (*Manifest, error) {
	m, err := readManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(version(m.Name, "current")); err == nil {
		return nil, fmt.Errorf("%s is already installed: `nosaic app update` replaces it", m.Name)
	}
	id, err := unpackVersion(m, archive)
	if err != nil {
		if pointsAt(m.Name, "current") == "" {
			os.RemoveAll(dir(m.Name))
		}
		return nil, err
	}
	if err := point(m.Name, "current", id); err != nil {
		os.RemoveAll(dir(m.Name))
		return nil, err
	}
	setRequested(m.Name, "idle")
	return m, nil
}

// Stage unpacks a new version of an installed unit beside the running
// one and returns its id; the supervisor switches to it (Update).
func Stage(manifestPath, archive string) (*Manifest, string, error) {
	m, err := readManifest(manifestPath)
	if err != nil {
		return nil, "", err
	}
	if _, err := load(m.Name); err != nil {
		return nil, "", err
	}
	id, err := unpackVersion(m, archive)
	return m, id, err
}

// Requested is what the operator last asked of a unit, "idle" when
// nothing was.
func Requested(name string) string {
	b, err := os.ReadFile(filepath.Join(dir(name), "requested"))
	if err != nil || strings.TrimSpace(string(b)) != "active" {
		return "idle"
	}
	return "active"
}

func setRequested(name, state string) error {
	tmp := filepath.Join(dir(name), ".requested")
	if err := os.WriteFile(tmp, []byte(state+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir(name), "requested"))
}

// Names is every installed unit, sorted.
func Names() []string {
	entries, _ := os.ReadDir(Root())
	var out []string
	for _, e := range entries {
		if _, err := load(e.Name()); err == nil {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// remove deletes an idle unit's files. Absent is success.
func remove(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q", name)
	}
	return os.RemoveAll(dir(name))
}
