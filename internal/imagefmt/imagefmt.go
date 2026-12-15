// Package imagefmt implements the Socker image format.
//
// A Socker image is a single tar (optionally gzipped) containing:
//
//	socker-manifest.json   {"schema":"socker/1", "config": {...}, "rootfs": "rootfs.tar.gz"}
//	rootfs.tar.gz          (or rootfs.tar) the container root filesystem
//
// A plain rootfs tar (docker-import style, no manifest) is also accepted:
// every entry in the archive is treated as the root filesystem and a default
// config (CMD ["/bin/sh"]) is synthesized.
//
// Docker-save archives and zip files are detected and rejected with a clear
// message: Socker runs Socker Hub images only.
package imagefmt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"socker/internal/store"
)

const ManifestName = "socker-manifest.json"

// BlobManifest is the manifest stored inside an image blob.
type BlobManifest struct {
	Schema     string            `json:"schema"` // "socker/1"
	Name       string            `json:"name,omitempty"`
	Arch       string            `json:"architecture,omitempty"`
	OS         string            `json:"os,omitempty"`
	Created    string            `json:"created,omitempty"`
	RootfsFile string            `json:"rootfs"` // "rootfs.tar.gz" | "rootfs.tar"
	RootfsSHA  string            `json:"rootfs_sha256,omitempty"`
	Config     store.ImageConfig `json:"config"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// DetectKind inspects the first bytes of a blob.
func DetectKind(data []byte) string {
	switch {
	case len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b:
		return "gzip"
	case len(data) >= 4 && bytes.Equal(data[:4], []byte("PK\x03\x04")):
		return "zip"
	case len(data) >= 262 && string(data[257:262]) == "ustar":
		return "tar"
	default:
		// tar readers tolerate short headers; ask the tar reader later
		return "unknown"
	}
}

// Extract pulls an image blob into the store under ref, returning the Image.
// blobPath is a local file containing the hub blob (tar/tar.gz/plain rootfs).
func Extract(ref string, blobPath string, digest string) (*store.Image, error) {
	dir := store.ImageDir(ref)
	rootfs := filepath.Join(dir, "rootfs")
	if err := os.MkdirAll(rootfs, 0755); err != nil {
		return nil, err
	}
	f, err := os.Open(blobPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var tr *tar.Reader
	var gzCloser io.Closer
	head := make([]byte, 262)
	n, _ := io.ReadFull(f, head)
	kind := "unknown"
	if n >= 2 {
		kind = DetectKind(head[:n])
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	switch kind {
	case "gzip":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("socker: invalid gzip image: %v", err)
		}
		gzCloser = gz
		tr = tar.NewReader(gz)
	case "zip":
		return nil, fmt.Errorf("socker: %s is not a valid Socker image (zip archive) — the hub needs a rootfs tar; build one with 'socker build' or 'socker import'", ref)
	case "tar":
		tr = tar.NewReader(f)
	default:
		// try tar anyway (some tars have nonstandard headers)
		tr = tar.NewReader(f)
	}

	var manifest *BlobManifest
	var rootfsFile string

	// Pass 1: read manifest + locate rootfs entry.
	type entry struct {
		h *tar.Header
	}
	var entries []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("socker: %s is not a valid Socker image (corrupt tar): %v", ref, err)
		}
		clean := strings.TrimPrefix(hdr.Name, "./")
		entries = append(entries, clean)
		if clean == ManifestName {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			var m BlobManifest
			if err := json.Unmarshal(data, &m); err != nil {
				return nil, fmt.Errorf("socker: invalid %s in image: %v", ManifestName, err)
			}
			manifest = &m
			continue
		}
	}
	if gzCloser != nil {
		gzCloser.Close()
	}

	if manifest == nil {
		// Was this a docker-save archive? (top-level manifest.json/index.json)
		for _, e := range entries {
			if e == "manifest.json" || e == "index.json" || e == "oci-layout" {
				return nil, fmt.Errorf("socker: %s looks like a Docker/OCI archive — Socker runs Socker Hub images only; convert with 'socker import' or rebuild via 'socker build'", ref)
			}
		}
	}

	// Pass 2: extract.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if kind == "gzip" {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		gzCloser = gz
		tr = tar.NewReader(gz)
	} else {
		tr = tar.NewReader(f)
	}

	var rootHasher = sha256.New()
	rootSize := int64(0)

	if manifest != nil {
		rootfsFile = manifest.RootfsFile
		if rootfsFile == "" {
			rootfsFile = "rootfs.tar.gz"
		}
		found := false
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			clean := strings.TrimPrefix(hdr.Name, "./")
			if clean != rootfsFile {
				continue
			}
			found = true
			n, err := extractRootfs(tr, rootfs, rootHasher, manifest.RootfsFile)
			if err != nil {
				return nil, err
			}
			rootSize = n
			break
		}
		if !found {
			return nil, fmt.Errorf("socker: image %s is missing its %s entry", ref, rootfsFile)
		}
	} else {
		// plain rootfs tar — every entry is the rootfs
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			clean := strings.TrimPrefix(hdr.Name, "./")
			if clean == "" || clean == "." || clean == ManifestName {
				continue
			}
			n, err := extractEntry(tr, rootfs, hdr, clean)
			if err != nil {
				return nil, err
			}
			rootSize += n
		}
	}
	if gzCloser != nil {
		gzCloser.Close()
	}

	cfg := store.ImageConfig{WorkingDir: "/", Cmd: []string{"/bin/sh"}, Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}}
	var plain bool
	if manifest != nil {
		mergeConfig(&cfg, &manifest.Config)
	} else {
		plain = true
	}

	img := &store.Image{
		Schema:     "socker/1",
		Name:       ref,
		Digest:     digest,
		Arch:       archOf(manifest),
		OS:         "linux",
		Created:    createdOf(manifest),
		Size:       rootSize,
		Config:     cfg,
		PlainRoots: plain,
	}
	if manifest != nil && manifest.RootfsSHA != "" {
		img.RootfsSHA = manifest.RootfsSHA
	} else {
		img.RootfsSHA = "sha256:" + hex.EncodeToString(rootHasher.Sum(nil))
	}
	img.ID = imageID(img)
	img.RepoTags = []string{ref}
	if err := store.SaveImage(img); err != nil {
		return nil, err
	}
	return img, nil
}

func archOf(m *BlobManifest) string {
	if m != nil && m.Arch != "" {
		return m.Arch
	}
	return arch()
}

func createdOf(m *BlobManifest) string {
	if m != nil && m.Created != "" {
		return m.Created
	}
	return time.Now().UTC().Format(time.RFC3339)
}

func mergeConfig(dst *store.ImageConfig, src *store.ImageConfig) {
	if src == nil {
		return
	}
	if len(src.Env) > 0 {
		dst.Env = mergeEnv(dst.Env, src.Env)
	}
	if len(src.Cmd) > 0 {
		dst.Cmd = src.Cmd
	}
	if len(src.Entrypoint) > 0 {
		dst.Entrypoint = src.Entrypoint
	}
	if src.WorkingDir != "" {
		dst.WorkingDir = src.WorkingDir
	}
	if src.User != "" {
		dst.User = src.User
	}
	if src.StopSignal != "" {
		dst.StopSignal = src.StopSignal
	}
	if len(src.ExposedPorts) > 0 {
		dst.ExposedPorts = src.ExposedPorts
	}
	if len(src.Volumes) > 0 {
		dst.Volumes = src.Volumes
	}
	if len(src.Labels) > 0 {
		if dst.Labels == nil {
			dst.Labels = map[string]string{}
		}
		for k, v := range src.Labels {
			dst.Labels[k] = v
		}
	}
}

// mergeEnv appends src entries overriding existing keys.
func mergeEnv(base, src []string) []string {
	out := append([]string{}, base...)
	for _, e := range src {
		k := strings.SplitN(e, "=", 2)[0]
		replaced := false
		for i, o := range out {
			if strings.SplitN(o, "=", 2)[0] == k {
				out[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return out
}

func imageID(img *store.Image) string {
	b, _ := json.Marshal(img.Config)
	h := sha256.New()
	h.Write(b)
	h.Write([]byte(img.Name))
	h.Write([]byte(img.RootfsSHA))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// extractRootfs streams a nested rootfs tar (possibly gzipped) into dir.
func extractRootfs(r io.Reader, dir string, hasher io.Writer, name string) (int64, error) {
	var total int64
	var inner *tar.Reader
	if strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".tgz") {
		gz, err := gzip.NewReader(io.TeeReader(r, hasher))
		if err != nil {
			return 0, fmt.Errorf("socker: rootfs layer is not valid gzip: %v", err)
		}
		defer gz.Close()
		inner = tar.NewReader(gz)
	} else {
		inner = tar.NewReader(io.TeeReader(r, hasher))
	}
	for {
		hdr, err := inner.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return total, fmt.Errorf("socker: corrupt rootfs layer: %v", err)
		}
		n, err := extractEntry(inner, dir, hdr, strings.TrimPrefix(hdr.Name, "./"))
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func safeJoin(root, rel string) (string, error) {
	clean := filepath.Clean("/" + rel)
	if clean == "/" {
		return root, nil
	}
	return filepath.Join(root, clean), nil
}

func extractEntry(r io.Reader, rootfs string, hdr *tar.Header, clean string) (int64, error) {
	target, err := safeJoin(rootfs, clean)
	if err != nil {
		return 0, err
	}
	if strings.HasSuffix(clean, "/") || hdr.Typeflag == tar.TypeDir {
		return 0, os.MkdirAll(target, os.FileMode(hdr.Mode)&0777)
	}
	switch hdr.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return 0, err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777)
		if err != nil {
			return 0, err
		}
		n, err := io.Copy(out, r)
		out.Close()
		if err != nil {
			return n, err
		}
		if hdr.AccessTime.Unix() > 0 || hdr.ModTime.Unix() > 0 {
			os.Chtimes(target, hdr.AccessTime, hdr.ModTime)
		}
		return n, nil
	case tar.TypeSymlink:
		os.MkdirAll(filepath.Dir(target), 0755)
		os.Remove(target)
		return 0, os.Symlink(hdr.Linkname, target)
	case tar.TypeLink:
		src, err := safeJoin(rootfs, hdr.Linkname)
		if err != nil {
			return 0, err
		}
		os.MkdirAll(filepath.Dir(target), 0755)
		os.Remove(target)
		return 0, os.Link(src, target)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		// skip device nodes (non-root cannot mknod anyway)
		return 0, nil
	default:
		return 0, nil
	}
}

/* ------------------------------------------------------------------ */
/* packing                                                            */
/* ------------------------------------------------------------------ */

// Pack creates an image blob (tar.gz with socker-manifest.json + rootfs.tar.gz)
// from a directory. Returns blob path + sha256 + size.
func Pack(rootfsDir string, cfg store.ImageConfig, name string) (string, string, int64, error) {
	tmp, err := os.CreateTemp("", "socker-pack-*.tar.gz")
	if err != nil {
		return "", "", 0, err
	}
	defer tmp.Close()

	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)

	// manifest first: pack config, compute rootfs hash later? Order matters:
	// manifest needs rootfs_sha256 — but we stream. Practical approach: hash
	// rootfs first by walking + hashing files, then write everything.
	rootHash := sha256.New()
	size := int64(0)
	err = filepath.Walk(rootfsDir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			n, _ := io.Copy(rootHash, f)
			size += n
		}
		return nil
	})
	if err != nil {
		return "", "", 0, err
	}

	bm := BlobManifest{
		Schema:     "socker/1",
		Name:       name,
		Arch:       arch(),
		OS:         "linux",
		Created:    time.Now().UTC().Format(time.RFC3339),
		RootfsFile: "rootfs.tar.gz",
		RootfsSHA:  "sha256:" + hex.EncodeToString(rootHash.Sum(nil)),
		Config:     cfg,
	}
	mb, _ := json.MarshalIndent(bm, "", "  ")

	if err := writeTarEntry(tw, ManifestName, bytes.NewReader(mb), int64(len(mb)), 0644); err != nil {
		return "", "", 0, err
	}

	// rootfs.tar.gz nested entry
	nested, err := os.CreateTemp("", "socker-rootfs-*.tar.gz")
	if err != nil {
		return "", "", 0, err
	}
	defer nested.Close()
	defer os.Remove(nested.Name())
	gz2 := gzip.NewWriter(nested)
	tw2 := tar.NewWriter(gz2)
	if err := tarDir(tw2, rootfsDir); err != nil {
		return "", "", 0, err
	}
	tw2.Close()
	gz2.Close()
	nested.Sync()
	st, _ := nested.Stat()
	nf, err := os.Open(nested.Name())
	if err != nil {
		return "", "", 0, err
	}
	defer nf.Close()
	nst, err := nf.Stat()
	if err != nil {
		return "", "", 0, err
	}
	if err := writeTarEntry(tw, "rootfs.tar.gz", nf, nst.Size(), 0644); err != nil {
		return "", "", 0, err
	}

	if err := tw.Close(); err != nil {
		return "", "", 0, err
	}
	if err := gz.Close(); err != nil {
		return "", "", 0, err
	}
	tmp.Sync()
	st, _ = tmp.Stat()

	h := sha256.New()
	nf.Seek(0, io.SeekStart)
	io.Copy(h, nf)
	tmp.Seek(0, io.SeekStart)
	return tmp.Name(), "sha256:" + hex.EncodeToString(h.Sum(nil)), st.Size(), nil
}

// PackPlainRootfs wraps an existing rootfs tar/tar.gz file into the socker
// image blob without touching its contents (used by import/save).
func PackPlainRootfs(rootfsTarGz string, cfg store.ImageConfig, name string) (string, string, int64, error) {
	tmp, err := os.CreateTemp("", "socker-pack-*.tar.gz")
	if err != nil {
		return "", "", 0, err
	}
	defer tmp.Close()
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)

	h := sha256.New()
	f, err := os.Open(rootfsTarGz)
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	_, _ = io.Copy(h, f)

	bm := BlobManifest{
		Schema:     "socker/1",
		Name:       name,
		Arch:       arch(),
		OS:         "linux",
		Created:    time.Now().UTC().Format(time.RFC3339),
		RootfsFile: "rootfs.tar.gz",
		RootfsSHA:  "sha256:" + hex.EncodeToString(h.Sum(nil)),
		Config:     cfg,
	}
	mb, _ := json.MarshalIndent(bm, "", "  ")
	if err := writeTarEntry(tw, ManifestName, bytes.NewReader(mb), int64(len(mb)), 0644); err != nil {
		return "", "", 0, err
	}
	f.Seek(0, io.SeekStart)
	st, _ := f.Stat()
	if err := writeTarEntry(tw, "rootfs.tar.gz", f, st.Size(), 0644); err != nil {
		return "", "", 0, err
	}
	tw.Close()
	gz.Close()
	tmp.Sync()
	st2, _ := tmp.Stat()
	h2 := sha256.New()
	tmp.Seek(0, io.SeekStart)
	io.Copy(h2, tmp)
	tmp.Seek(0, io.SeekStart)
	return tmp.Name(), "sha256:" + hex.EncodeToString(h2.Sum(nil)), st2.Size(), nil
}

func writeTarEntry(tw *tar.Writer, name string, r io.Reader, size int64, mode int64) error {
	hdr := &tar.Header{Name: name, Mode: mode, Size: size, Typeflag: tar.TypeReg, ModTime: time.Now()}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := io.Copy(tw, r)
	return err
}

// tarDir writes dir recursively into tw (relative paths, ./ prefix stripped).
func tarDir(tw *tar.Writer, dir string) error {
	return filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		hdr.ModTime = fi.ModTime()
		hdr.AccessTime = time.Time{}
		hdr.ChangeTime = time.Time{}
		switch {
		case fi.IsDir():
			hdr.Typeflag = tar.TypeDir
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			return nil
		case fi.Mode()&os.ModeSymlink != 0:
			link, _ := os.Readlink(p)
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = link
			return tw.WriteHeader(hdr)
		case fi.Mode().IsRegular():
			hdr.Typeflag = tar.TypeReg
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		default:
			return nil // sockets/devices skipped
		}
	})
}

// TarRootfsDir creates a plain rootfs tar.gz (for export/import sources).
func TarRootfsDir(dir, out string) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tarDir(tw, dir); err != nil {
		return err
	}
	tw.Close()
	gz.Close()
	return nil
}

func arch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}
