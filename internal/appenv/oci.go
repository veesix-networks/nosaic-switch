// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// An OCI image layout (image-spec, image-layout.md) as one tar archive:
// index.json names a manifest, a manifest names a config and layers, and
// every one of them is a blob under blobs/<algorithm>/<digest>. `docker
// save` and `skopeo copy ... oci-archive:` both write it.

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Platform  *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform"`
}

type index struct {
	Manifests []descriptor `json:"manifests"`
}

type manifest struct {
	Config descriptor   `json:"config"`
	Layers []descriptor `json:"layers"`
	// An index and a manifest share a media type family; a nested index
	// is how one name carries an image per architecture.
	Manifests []descriptor `json:"manifests"`
}

// ImageConfig is what the image says about how it runs.
type ImageConfig struct {
	Config struct {
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
		Env        []string `json:"Env"`
		WorkingDir string   `json:"WorkingDir"`
	} `json:"config"`
	Architecture string `json:"architecture"`
}

// Unpack extracts the archive's image for this machine's architecture
// into rootfs and returns its config.
func Unpack(archive, rootfs string) (*ImageConfig, error) {
	stage, err := os.MkdirTemp(filepath.Dir(rootfs), ".layout-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if err := untar(archive, stage, false); err != nil {
		return nil, fmt.Errorf("%s: %w", archive, err)
	}

	var idx index
	if err := readJSON(filepath.Join(stage, "index.json"), &idx); err != nil {
		return nil, fmt.Errorf("%s is not an OCI image layout: %w", archive, err)
	}
	m, err := pick(stage, idx.Manifests)
	if err != nil {
		return nil, err
	}
	var cfg ImageConfig
	if err := verify(stage, m.Config.Digest); err != nil {
		return nil, err
	}
	if err := readJSON(blob(stage, m.Config.Digest), &cfg); err != nil {
		return nil, err
	}
	if cfg.Architecture != "" && cfg.Architecture != runtime.GOARCH {
		return nil, fmt.Errorf("the image is for %s and this switch is %s", cfg.Architecture, runtime.GOARCH)
	}
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		return nil, err
	}
	for _, l := range m.Layers {
		if err := verify(stage, l.Digest); err != nil {
			return nil, err
		}
		if err := untar(blob(stage, l.Digest), rootfs, true); err != nil {
			return nil, fmt.Errorf("layer %s: %w", l.Digest, err)
		}
	}
	return &cfg, nil
}

// pick follows the index to the manifest for this architecture.
func pick(stage string, ds []descriptor) (*manifest, error) {
	for depth := 0; depth < 3; depth++ {
		var chosen *descriptor
		for i := range ds {
			p := ds[i].Platform
			if p == nil || (p.Architecture == runtime.GOARCH && (p.OS == "" || p.OS == "linux")) {
				chosen = &ds[i]
				break
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("the image holds nothing for linux/%s", runtime.GOARCH)
		}
		var m manifest
		if err := verify(stage, chosen.Digest); err != nil {
			return nil, err
		}
		if err := readJSON(blob(stage, chosen.Digest), &m); err != nil {
			return nil, err
		}
		if len(m.Manifests) == 0 {
			return &m, nil
		}
		ds = m.Manifests
	}
	return nil, errors.New("the image's index nests too deep")
}

func blob(stage, digest string) string {
	alg, hex, _ := strings.Cut(digest, ":")
	return filepath.Join(stage, "blobs", alg, hex)
}

// verify checks a blob against the digest that names it. An image is
// content addressed from its index down, so a blob that hashes to its
// name is the blob the index's author meant: a truncated download, a
// flipped bit on flash and a swapped layer are all caught here. It says
// nothing about who the author was; that is a signature's job, and
// there is none yet (docs/apps.md).
func verify(stage, digest string) error {
	alg, want, ok := strings.Cut(digest, ":")
	if !ok || alg != "sha256" || len(want) != 64 || strings.ContainsAny(want, "/.") {
		return fmt.Errorf("digest %q is not a sha256 digest", digest)
	}
	f, err := os.Open(blob(stage, digest))
	if err != nil {
		return fmt.Errorf("the image names %s and does not hold it", digest)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("blob %s hashes to %s: the image is damaged or was altered", digest, got)
	}
	return nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// untar extracts a tar, gzipped or not, under dir. As a layer it applies
// whiteouts (image-spec, layer.md): `.wh.<name>` removes name, and
// `.wh..wh..opq` empties the directory it sits in.
func untar(path, dir string, layer bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	magic := make([]byte, 2)
	if _, err := io.ReadFull(f, magic); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		f.Seek(0, io.SeekStart)
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	} else {
		f.Seek(0, io.SeekStart)
	}

	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean("/" + h.Name)
		if name == "/" {
			continue
		}
		// The parent is resolved inside dir, symlinks included: a layer
		// that makes `x -> /etc` and then writes `x/passwd` lands in
		// the root filesystem's own etc, never the switch's.
		parent, err := within(dir, filepath.Dir(name))
		if err != nil {
			return fmt.Errorf("entry %q: %w", h.Name, err)
		}
		target := filepath.Join(parent, filepath.Base(name))
		base := filepath.Base(name)
		if layer && base == ".wh..wh..opq" {
			entries, _ := os.ReadDir(filepath.Dir(target))
			for _, e := range entries {
				os.RemoveAll(filepath.Join(filepath.Dir(target), e.Name()))
			}
			continue
		}
		if layer && strings.HasPrefix(base, ".wh.") {
			os.RemoveAll(filepath.Join(filepath.Dir(target), strings.TrimPrefix(base, ".wh.")))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(h.Mode)&0o777|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			os.Remove(target)
			// Permission bits only: no setuid or setgid file comes out
			// of an image, whatever its layer says.
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		case tar.TypeSymlink:
			os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			os.Remove(target)
			src, err := within(dir, filepath.Dir(filepath.Clean("/"+h.Linkname)))
			if err != nil {
				return fmt.Errorf("entry %q: %w", h.Name, err)
			}
			if err := os.Link(filepath.Join(src, filepath.Base(h.Linkname)), target); err != nil {
				return err
			}
		}
	}
}

// within resolves path under root the way a process chrooted there
// would: every symlink met on the way is followed as though root were
// "/", so no component can name anything outside. The result is a real
// path under root; components that do not exist yet are kept as given.
func within(root, path string) (string, error) {
	cur := "/"
	rest := strings.Split(strings.Trim(filepath.Clean("/"+path), "/"), "/")
	for hops := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		if c == "" || c == "." {
			continue
		}
		if c == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(filepath.Join(root, next))
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return "", errors.New("too many symlinks")
		}
		link, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(link) {
			cur = "/"
		}
		rest = append(strings.Split(strings.Trim(link, "/"), "/"), rest...)
	}
	return filepath.Join(root, cur), nil
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
