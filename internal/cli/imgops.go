package cli

// imgops.go — image operations: pull, push, search, login, logout, tag,
// rmi, save, load, import, export, commit, and prune commands.

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"socker/internal/imagefmt"
	"socker/internal/registry"
	"socker/internal/store"
	"socker/internal/units"
)

/* ------------------------------- pull ------------------------------ */

func CmdPull(argv []string) error {
	a, err := parse(argv, spec{
		"q": {kindBool}, "quiet": {kindBool},
		"platform": {kindValue},
		"all-tags": {kindBool},
	}, "pull")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker pull' requires an image reference\nSocker pulls from Socker Hub only: socker pull namespace/image:tag")
	}
	full, err := registry.NormalizeRef(a.rest[0])
	if err != nil {
		return err
	}
	_, err = pullImage(full, a.Bool("q"))
	return err
}

// pullImage downloads and installs an image, docker-like output.
func pullImage(full string, quiet bool) (*store.Image, error) {
	cfg, err := store.LoadConfig()
	if err != nil {
		return nil, err
	}
	reg := registry.New(cfg)

	if !quiet {
		fmt.Printf("Pulling from %s\n", full)
		fmt.Printf("Hub: %s\n", reg.Base)
	}
	tmp := filepath.Join(store.Dir(), "pull.tmp")
	digest, size, err := reg.Download(full, tmp)
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp)

	img, err := imagefmt.Extract(full, tmp, digest)
	if err != nil {
		return nil, err
	}
	if !quiet {
		fmt.Printf("Digest: %s  (%s)\n", digest[:19]+"…", units.HumanSize(size))
		fmt.Printf("Status: Downloaded newer image for %s\n", full)
	}
	store.EmitEvent("pull", img.ID, full)
	return img, nil
}

/* ------------------------------- push ------------------------------ */

func CmdPush(argv []string) error {
	a, err := parse(argv, spec{"q": {kindBool}, "quiet": {kindBool}}, "push")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker push' requires an image reference (namespace/image:tag)")
	}
	ref, err := registry.NormalizeRef(a.rest[0])
	if err != nil {
		return err
	}
	img, err := store.LoadImage(ref)
	if err != nil {
		return err
	}
	cfg, _ := store.LoadConfig()
	reg := registry.New(cfg)

	if !a.Bool("q") {
		fmt.Printf("Pushing %s to %s\n", ref, reg.Base)
	}
	blob, digest, size, err := packStoredImage(img, ref)
	if err != nil {
		return err
	}
	defer os.Remove(blob)
	rsize, rsha, err := reg.Push(ref, blob)
	if err != nil {
		return err
	}
	if rsize == 0 {
		rsize, rsha = size, digest
	}
	img.Digest = rsha
	store.SaveImage(img)
	if !a.Bool("q") {
		fmt.Printf("Digest: %s\n", rsha)
		fmt.Printf("Size:   %s\n", units.HumanSize(rsize))
		fmt.Printf("Status: published %s — visible at %s/\n", ref, reg.Base)
	}
	return nil
}

// packStoredImage builds the hub blob (tar.gz) from a stored image.
func packStoredImage(img *store.Image, ref string) (string, string, int64, error) {
	cfg := img.Config
	if !img.PlainRoots {
		// keep config as-is
	}
	return imagefmt.Pack(filepath.Join(store.ImageDir(img.Name), "rootfs"), cfg, ref)
}

/* ------------------------------ search ----------------------------- */

func CmdSearch(argv []string) error {
	a, err := parse(argv, spec{
		"q": {kindBool}, "quiet": {kindBool},
		"limit":  {kindValue},
		"filter": {kindSlice}, "f": {kindSlice},
		"no-trunc": {kindBool}, "format": {kindValue},
	}, "search")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker search' requires a term")
	}
	term := strings.ToLower(a.rest[0])
	cfg, _ := store.LoadConfig()
	reg := registry.New(cfg)
	cat, err := reg.Catalog()
	if err != nil {
		return err
	}
	if a.Bool("q") {
		for _, im := range cat.Images {
			if term == "" || strings.Contains(strings.ToLower(im.Name), term) {
				fmt.Println(im.Name)
			}
		}
		return nil
	}
	fmt.Printf("%-40s %-14s %s\n", "NAME", "SIZE", "PUBLISHED")
	for _, im := range cat.Images {
		if term != "" && !strings.Contains(strings.ToLower(im.Name), term) {
			continue
		}
		pub := time.Unix(im.Created, 0).Format("2006-01-02")
		fmt.Printf("%-40s %-14s %s\n", truncate(im.Name, 38), units.HumanSize(im.Size), pub)
	}
	return nil
}

/* ------------------------------ login ------------------------------ */

func CmdLogin(argv []string) error {
	a, err := parse(argv, spec{
		"u": {kindValue}, "username": {kindValue},
		"p": {kindValue}, "password": {kindValue},
		"t": {kindValue}, "token": {kindValue},
	}, "login")
	if err != nil {
		return err
	}
	cfg, _ := store.LoadConfig()
	regURL := cfg.RegistryURL()
	token := a.Str("token", a.Str("t", os.Getenv("SOCKER_HUB_ADMIN_TOKEN")))
	if token == "" {
		fmt.Printf("Socker Hub: %s\n", regURL)
		fmt.Print("Admin publisher token (input hidden): ")
		tk, err := readPassword()
		if err != nil || tk == "" {
			return fmt.Errorf("socker: token required (get it from the hub owner)")
		}
		token = tk
	}
	// verify token against the hub by attempting a harmless catalog fetch +
	// storing; PUT verification happens at push time (hub has no /whoami).
	if _, err := registry.New(cfg).Health(); err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: hub unreachable: %v\n", err)
	}
	email := a.Str("username", a.Str("u", ""))
	if cfg.Auths == nil {
		cfg.Auths = map[string]store.RegistryAuth{}
	}
	cfg.Auths[regURL] = store.RegistryAuth{Token: token, Email: email}
	if err := cfg.Save(); err != nil {
		return err
	}
	fmt.Printf("Login Succeeded — publisher credentials stored in %s\n", filepath.Join(store.Dir(), "config.json"))
	return nil
}

func CmdLogout(argv []string) error {
	_, _ = parse(argv, spec{}, "logout")
	cfg, _ := store.LoadConfig()
	regURL := cfg.RegistryURL()
	if cfg.Auths != nil {
		delete(cfg.Auths, regURL)
	}
	cfg.Save()
	fmt.Printf("Removed login credentials for %s\n", regURL)
	return nil
}

// readPassword reads a token with minimal echo suppression (termios).
func readPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	st, restore := termiosSave(fd)
	if restore != nil {
		defer restore()
	}
	if st != nil {
		st.Lflag &^= 0x8 /*ECHO*/
		termiosSet(fd, st)
	}
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	fmt.Println()
	return strings.TrimSpace(line), err
}

/* -------------------------------- tag ------------------------------ */

func CmdTag(argv []string) error {
	_, _ = parse(argv, spec{}, "tag")
	if len(argv) != 2 {
		return fmt.Errorf("socker: 'socker tag' requires 2 arguments: IMAGE NEW_REF")
	}
	src, err := registry.NormalizeRef(argv[0])
	if err != nil {
		if _, e := store.LoadImage(argv[0]); e != nil {
			return err
		}
		src = argv[0]
	}
	dst, err := registry.NormalizeRef(argv[1])
	if err != nil {
		return err
	}
	img, err := store.LoadImage(src)
	if err != nil {
		return err
	}
	// copy the image dir under the new name
	newDir := store.ImageDir(dst)
	if err := os.MkdirAll(newDir, 0755); err != nil {
		return err
	}
	if err := copyTree(filepath.Join(store.ImageDir(src), "rootfs"), filepath.Join(newDir, "rootfs")); err != nil {
		return err
	}
	img.Name = dst
	img.RepoTags = []string{dst}
	if err := store.SaveImage(img); err != nil {
		return err
	}
	store.EmitEvent("tag", img.ID, dst)
	return nil
}

/* -------------------------------- rmi ------------------------------ */

func CmdRMI(argv []string) error {
	a, err := parse(argv, spec{"f": {kindBool}, "force": {kindBool}}, "rmi")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker rmi' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		img, err := store.LoadImage(ref)
		if err != nil {
			return err
		}
		// refuse when a container uses it
		for _, c := range store.ListContainers() {
			if c.Image == img.Name {
				if !a.Bool("f") {
					return fmt.Errorf("socker: conflict: image %s is used by container %s (delete it first or use -f)", img.Name, c.ID)
				}
			}
		}
		os.RemoveAll(store.ImageDir(img.Name))
		store.EmitEvent("untag", img.ID, img.Name)
		if !a.Bool("f") {
			fmt.Printf("Untagged: %s\n", img.Name)
		}
		fmt.Printf("Deleted: sha256:%s\n", img.ID)
	}
	return nil
}

/* ------------------------------- save ------------------------------ */

func CmdSave(argv []string) error {
	a, err := parse(argv, spec{"o": {kindValue}, "output": {kindValue}, "q": {kindBool}}, "save")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker save' requires an image")
	}
	img, err := store.LoadImage(a.rest[0])
	if err != nil {
		return err
	}
	blob, _, _, err := packStoredImage(img, img.Name)
	if err != nil {
		return err
	}
	defer os.Remove(blob)
	out := a.Str("output", a.Str("o", ""))
	if out == "" {
		f := os.Stdout
		if !a.Bool("q") {
			fmt.Fprintln(os.Stderr, "writing image to stdout — use -o FILE to avoid mixing output")
		}
		in, _ := os.Open(blob)
		defer in.Close()
		io.Copy(f, in)
		return nil
	}
	in, err := os.Open(blob)
	if err != nil {
		return err
	}
	defer in.Close()
	dst, err := os.Create(out)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, in)
	dst.Close()
	if err != nil {
		return err
	}
	if !a.Bool("q") {
		fmt.Fprintf(os.Stderr, "saved %s to %s (%s)\n", img.Name, out, units.HumanSize(n))
	}
	return nil
}

/* ------------------------------- load ------------------------------ */

func CmdLoad(argv []string) error {
	a, err := parse(argv, spec{"i": {kindValue}, "input": {kindValue}, "q": {kindBool}, "quiet": {kindBool}}, "load")
	if err != nil {
		return err
	}
	src := a.Str("input", a.Str("i", ""))
	var data io.Reader
	if src == "" {
		data = os.Stdin
	} else {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		data = f
	}
	tmp := filepath.Join(store.Dir(), "load.tmp")
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, data)
	out.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// manifest name?
	ref, err := peekManifestName(tmp)
	if err != nil || ref == "" {
		os.Remove(tmp)
		return fmt.Errorf("socker: not a Socker image archive (missing socker-manifest.json)")
	}
	img, err := imagefmt.Extract(ref, tmp, "sha256:local")
	if err != nil {
		return err
	}
	if !a.Bool("q") {
		fmt.Printf("Loaded image: %s (%s)\n", ref, units.HumanSize(n))
	}
	store.EmitEvent("load", img.ID, ref)
	return nil
}

// peekManifestName streams the blob and reads the manifest "name" field
// without extracting anything.
func peekManifestName(blobPath string) (string, error) {
	f, err := os.Open(blobPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 2)
	io.ReadFull(f, head)
	f.Seek(0, io.SeekStart)
	var r io.Reader = f
	if head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("no manifest")
		}
		if err != nil {
			return "", err
		}
		clean := strings.TrimPrefix(hdr.Name, "./")
		if clean == imagefmt.ManifestName {
			var m struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(tr).Decode(&m); err != nil {
				return "", err
			}
			if m.Name == "" {
				return "", fmt.Errorf("manifest has no name")
			}
			return m.Name, nil
		}
	}
}

/* ------------------------- import / export ------------------------- */

func CmdImport(argv []string) error {
	a, err := parse(argv, spec{
		"change": {kindSlice}, "c": {kindSlice},
		"message": {kindValue}, "m": {kindValue},
		"platform": {kindValue},
	}, "import")
	if err != nil {
		return err
	}
	if len(a.rest) < 1 {
		return fmt.Errorf("socker: 'socker import' requires: socker import [FILE|-] IMAGE_REF")
	}
	src := a.rest[0]
	refArg := ""
	if len(a.rest) > 1 {
		refArg = a.rest[1]
	}
	ref, err := registry.NormalizeRef(refArg)
	if err != nil {
		return err
	}
	tmp := filepath.Join(store.Dir(), "import.tmp")
	if src == "-" {
		out, _ := os.Create(tmp)
		io.Copy(out, os.Stdin)
		out.Close()
	} else {
		// ensure gzip: import accepts tar or tar.gz or dir? docker: file or URL
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			if err := imagefmt.TarRootfsDir(src, tmp); err != nil {
				return err
			}
		} else {
			in, err := os.Open(src)
			if err != nil {
				return err
			}
			out, err := os.Create(tmp)
			if err != nil {
				in.Close()
				return err
			}
			io.Copy(out, in)
			out.Close()
			in.Close()
			normalizeGzip(tmp)
		}
	}
	cfg := store.ImageConfig{
		Cmd: []string{"/bin/sh"},
		Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	}
	for _, ch := range append(a.List("change"), a.List("c")...) {
		applyChange(&cfg, ch)
	}
	blob, digest, _, err := imagefmt.PackPlainRootfs(tmp, cfg, ref)
	if err != nil {
		return err
	}
	defer os.Remove(blob)
	os.Remove(tmp)
	img, err := imagefmt.Extract(ref, blob, digest)
	if err != nil {
		return err
	}
	fmt.Println(img.ID)
	store.EmitEvent("import", img.ID, ref)
	return nil
}

func applyChange(cfg *store.ImageConfig, ch string) {
	kv := strings.SplitN(ch, "=", 2)
	if len(kv) != 2 {
		return
	}
	switch strings.ToUpper(kv[0]) {
	case "CMD":
		cfg.Cmd = shellWords(kv[1])
	case "ENTRYPOINT":
		cfg.Entrypoint = shellWords(kv[1])
	case "ENV":
		if cfg.Env == nil {
			cfg.Env = []string{}
		}
		cfg.Env = append(cfg.Env, kv[1])
	case "WORKDIR":
		cfg.WorkingDir = kv[1]
	case "EXPOSE":
		if cfg.ExposedPorts == nil {
			cfg.ExposedPorts = map[string]struct{}{}
		}
		cfg.ExposedPorts[kv[1]] = struct{}{}
	case "USER":
		cfg.User = kv[1]
	case "LABEL":
		p := strings.SplitN(kv[1], "=", 2)
		if cfg.Labels == nil {
			cfg.Labels = map[string]string{}
		}
		if len(p) == 2 {
			cfg.Labels[p[0]] = p[1]
		} else {
			cfg.Labels[p[0]] = ""
		}
	case "STOPSIGNAL":
		cfg.StopSignal = kv[1]
	}
}

func CmdExport(argv []string) error {
	a, err := parse(argv, spec{"o": {kindValue}, "output": {kindValue}, "q": {kindBool}}, "export")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker export' requires a container")
	}
	c, err := store.LoadContainer(a.rest[0])
	if err != nil {
		return err
	}
	out := a.Str("output", a.Str("o", ""))
	if out == "" {
		fmt.Fprintln(os.Stderr, "socker: use -o FILE to export (stdout piping is unsafe here)")
		return fmt.Errorf("socker: -o required")
	}
	if err := imagefmt.TarRootfsDir(store.ContRootfs(c.ID), out); err != nil {
		return err
	}
	if !a.Bool("q") {
		st, _ := os.Stat(out)
		fmt.Fprintf(os.Stderr, "exported container %s rootfs to %s (%s)\n", c.ID, out, units.HumanSize(st.Size()))
	}
	return nil
}

/* ------------------------------ commit ----------------------------- */

func CmdCommit(argv []string) error {
	a, err := parse(argv, spec{
		"c": {kindSlice}, "change": {kindSlice},
		"m": {kindValue}, "message": {kindValue},
		"a": {kindValue}, "author": {kindValue},
		"p": {kindBool}, "pause": {kindBool}, "q": {kindBool},
	}, "commit")
	if err != nil {
		return err
	}
	if len(a.rest) < 2 {
		return fmt.Errorf("socker: 'socker commit' requires: socker commit CONTAINER IMAGE_REF")
	}
	c, err := store.LoadContainer(a.rest[0])
	if err != nil {
		return err
	}
	ref, err := registry.NormalizeRef(a.rest[1])
	if err != nil {
		return err
	}
	cfg := c.ConfigObj
	if cfg.Cmd == nil {
		cfg.Cmd = []string{"/bin/sh"}
	}
	for _, ch := range append(a.List("change"), a.List("c")...) {
		applyChange(&cfg, ch)
	}
	blob, digest, _, err := imagefmt.Pack(store.ContRootfs(c.ID), cfg, ref)
	if err != nil {
		return err
	}
	defer os.Remove(blob)
	img, err := imagefmt.Extract(ref, blob, digest)
	if err != nil {
		return err
	}
	if !a.Bool("q") {
		fmt.Println(img.ID)
	}
	store.EmitEvent("commit", img.ID, ref)
	return nil
}

/* ------------------------------ prunes ----------------------------- */

func CmdContainerPrune(argv []string) error {
	a, err := parse(argv, spec{"f": {kindBool}, "force": {kindBool}, "filter": {kindSlice}}, "prune")
	if err != nil {
		return err
	}
	var removed []string
	var reclaimed int64
	for _, c := range store.ListContainers() {
		c2, _ := store.RefreshState(c)
		if c2.State.Status == "exited" || c2.State.Status == "created" {
			removed = append(removed, c2.ID)
			reclaimed += dirSize(store.ContainerDir(c2.ID))
			os.RemoveAll(store.ContainerDir(c2.ID))
			store.EmitEvent("destroy", c2.ID, c2.Image)
		}
	}
	for _, id := range removed {
		fmt.Println("Deleted:", id)
	}
	fmt.Printf("Total reclaimed space: %s\n", units.HumanBytesBinary(reclaimed))
	_ = a
	return nil
}

func CmdImagePrune(argv []string) error {
	a, err := parse(argv, spec{"f": {kindBool}, "force": {kindBool}, "a": {kindBool}, "all": {kindBool}, "filter": {kindSlice}}, "prune")
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, c := range store.ListContainers() {
		used[c.Image] = true
	}
	var removed []string
	var reclaimed int64
	for _, im := range store.ListImages() {
		unused := !used[im.Name]
		dangling := !unused // placeholder logic inverted below
		_ = dangling
		should := unused
		if a.Bool("a") {
			should = unused
		}
		if should {
			removed = append(removed, im.Name)
			reclaimed += dirSize(store.ImageDir(im.Name))
			os.RemoveAll(store.ImageDir(im.Name))
			store.EmitEvent("untag", im.ID, im.Name)
		}
	}
	for _, n := range removed {
		fmt.Println("Untagged:", n)
	}
	fmt.Printf("Total reclaimed space: %s\n", units.HumanBytesBinary(reclaimed))
	_ = a
	return nil
}

func CmdSystemPrune(argv []string) error {
	a, err := parse(argv, spec{"f": {kindBool}, "force": {kindBool}, "a": {kindBool}, "all": {kindBool}, "v": {kindBool}}, "prune")
	if err != nil {
		return err
	}
	_ = a
	fmt.Println("Deleted Containers:")
	CmdContainerPrune([]string{"-f"})
	fmt.Println("\nDeleted Images:")
	CmdImagePrune([]string{"-f"})
	return nil
}
