package cli

// build.go — `socker build` with Sockerfile (docker-parity instructions).

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"socker/internal/engine"
	"socker/internal/imagefmt"
	"socker/internal/registry"
	"socker/internal/store"
)

type buildState struct {
	cfg       store.ImageConfig
	rootfs    string // build rootfs dir
	from      string
	createdBy []string
}

// CmdBuild implements `socker build [-t ref] [-f file] context`.
func CmdBuild(argv []string) error {
	a, err := parse(argv, spec{
		"t": {kindSlice}, "tag": {kindSlice},
		"f": {kindValue}, "file": {kindValue},
		"q": {kindBool}, "quiet": {kindBool},
		"no-cache": {kindBool},
		"pull":     {kindBool},
		"rm":       {kindBool},
		"force-rm": {kindBool},
		"memory":   {kindValue}, "m": {kindValue},
		"cpus":      {kindValue},
		"build-arg": {kindSlice},
		"label":     {kindSlice},
		"platform":  {kindValue},
	}, "build")
	if err != nil {
		return err
	}
	ctx := "."
	if len(a.rest) > 0 {
		ctx = a.rest[0]
	}
	tags := append(a.List("t"), a.List("tag")...)
	if len(tags) == 0 {
		return fmt.Errorf("socker: 'socker build' requires -t IMAGE_REF")
	}
	dockerfile := a.Str("file", a.Str("f", ""))
	if dockerfile == "" {
		dockerfile = filepath.Join(ctx, "Sockerfile")
	}
	if _, err := os.Stat(dockerfile); err != nil {
		alt := filepath.Join(ctx, "Dockerfile")
		if _, err2 := os.Stat(alt); err2 == nil {
			dockerfile = alt
		} else {
			return fmt.Errorf("socker: cannot find %s (or Dockerfile) in build context", dockerfile)
		}
	}

	steps, err := parseSockerfile(dockerfile)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		return fmt.Errorf("socker: empty Sockerfile")
	}

	var b *buildState
	for i, step := range steps {
		fmt.Printf("Step %d/%d : %s\n", i+1, len(steps), step.raw)
		switch step.instr {
		case "FROM":
			ref := step.args[0]
			if b != nil {
				return fmt.Errorf("socker: multiple FROM not supported yet (no multi-stage)")
			}
			img, err := resolveImage(ref, true)
			if err != nil {
				return err
			}
			b = &buildState{cfg: img.Config, from: img.Name}
			tmp, err := os.MkdirTemp("", "socker-build-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmp)
			if err := copyTree(filepath.Join(store.ImageDir(img.Name), "rootfs"), tmp); err != nil {
				return err
			}
			b.rootfs = tmp
			if len(step.args) > 1 && strings.EqualFold(step.args[0], "AS") {
				// stage name — single-stage only, ignored
			}
		case "RUN":
			if b == nil {
				return fmt.Errorf("socker: RUN before FROM")
			}
			shellCmd := strings.Join(step.args, " ")
			if err := buildRun(b, shellCmd); err != nil {
				return fmt.Errorf("socker: build failed at RUN: %v", err)
			}
			b.createdBy = append(b.createdBy, shellCmd)
		case "COPY", "ADD":
			if b == nil {
				return fmt.Errorf("socker: %s before FROM", step.instr)
			}
			if len(step.args) < 2 {
				return fmt.Errorf("socker: %s needs SRC DST", step.instr)
			}
			dst := step.args[len(step.args)-1]
			srcs := step.args[:len(step.args)-1]
			for _, s := range srcs {
				if step.instr == "ADD" && (strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")) {
					if err := buildAddURL(b, s, dst); err != nil {
						return err
					}
					continue
				}
				if err := buildCopy(b, ctx, s, dst, step.instr == "ADD"); err != nil {
					return err
				}
			}
		case "ENV":
			// docker forms: ENV k=v (one), ENV k1=v1 k2=v2 (multiple pairs),
			// ENV k v (legacy two-word form when args[0] has no '=')
			if len(step.args) == 2 && !strings.Contains(step.args[0], "=") {
				setEnv(&b.cfg, step.args[0], step.args[1])
				break
			}
			for _, a := range step.args {
				kv := strings.SplitN(a, "=", 2)
				if len(kv) == 2 {
					setEnv(&b.cfg, kv[0], kv[1])
				}
			}
		case "WORKDIR":
			if b == nil {
				return fmt.Errorf("socker: WORKDIR before FROM")
			}
			wd := step.args[0]
			if !strings.HasPrefix(wd, "/") {
				wd = strings.TrimSuffix(b.cfg.WorkingDir, "/") + "/" + wd
			}
			os.MkdirAll(filepath.Join(b.rootfs, wd), 0755)
			b.cfg.WorkingDir = wd
		case "CMD":
			b.cfg.Cmd = step.args
		case "ENTRYPOINT":
			b.cfg.Entrypoint = step.args
		case "EXPOSE":
			if b.cfg.ExposedPorts == nil {
				b.cfg.ExposedPorts = map[string]struct{}{}
			}
			for _, p := range step.args {
				p = strings.ToLower(p)
				if !strings.Contains(p, "/") {
					p += "/tcp"
				}
				b.cfg.ExposedPorts[p] = struct{}{}
			}
		case "LABEL":
			for _, la := range step.args {
				kv := strings.SplitN(la, "=", 2)
				if b.cfg.Labels == nil {
					b.cfg.Labels = map[string]string{}
				}
				if len(kv) == 2 {
					b.cfg.Labels[kv[0]] = kv[1]
				}
			}
		case "USER":
			b.cfg.User = step.args[0]
		case "VOLUME":
			if b.cfg.Volumes == nil {
				b.cfg.Volumes = map[string]struct{}{}
			}
			for _, v := range step.args {
				b.cfg.Volumes[v] = struct{}{}
			}
		case "STOPSIGNAL":
			b.cfg.StopSignal = step.args[0]
		case "SHELL":
			// recorded but RUN always uses /bin/sh on rootless (documented)
		case "ARG":
			// build args are accepted and ignored (no substitution engine yet)
		case "MAINTAINER":
			if b.cfg.Labels == nil {
				b.cfg.Labels = map[string]string{}
			}
			b.cfg.Labels["maintainer"] = strings.Join(step.args, " ")
		default:
			return fmt.Errorf("socker: unknown instruction %s in Sockerfile", step.instr)
		}
	}

	if b == nil {
		return fmt.Errorf("socker: Sockerfile has no FROM")
	}
	ref, err := registry.NormalizeRef(tags[0])
	if err != nil {
		return err
	}
	fmt.Printf("Packing image %s ...\n", ref)
	blob, digest, _, err := imagefmt.Pack(b.rootfs, b.cfg, ref)
	if err != nil {
		return err
	}
	defer os.Remove(blob)
	img, err := imagefmt.Extract(ref, blob, digest)
	if err != nil {
		return err
	}
	// extra tags
	for _, t := range tags[1:] {
		if t2, err := registry.NormalizeRef(t); err == nil {
			img2 := *img
			img2.Name = t2
			img2.RepoTags = []string{t2}
			os.MkdirAll(store.ImageDir(t2), 0755)
			copyTree(filepath.Join(store.ImageDir(ref), "rootfs"), filepath.Join(store.ImageDir(t2), "rootfs"))
			store.SaveImage(&img2)
		}
	}
	fmt.Printf("Successfully built %s\n", img.ID)
	fmt.Printf("Successfully tagged %s\n", ref)
	store.EmitEvent("build", img.ID, ref)
	return nil
}

func setEnv(cfg *store.ImageConfig, k, v string) {
	for i, e := range cfg.Env {
		if strings.SplitN(e, "=", 2)[0] == k {
			cfg.Env[i] = k + "=" + v
			return
		}
	}
	cfg.Env = append(cfg.Env, k+"="+v)
}

// buildRun executes RUN inside the build rootfs via proot (host network).
func buildRun(b *buildState, shellCmd string) error {
	wd := b.cfg.WorkingDir
	if wd == "" {
		wd = "/"
	}
	chain, err := engine.ChainForRootfs(b.rootfs, b.cfg.User, wd, nil, []string{"/bin/sh", "-c", shellCmd})
	if err != nil {
		return err
	}
	cmd := exec.Command(chain[0], chain[1:]...)
	cmd.Env = append(b.cfg.Env,
		"HOSTNAME=socker-build",
		"HOME=/root",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"SOCKER_BUILD=1")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("command %q failed: %v", shellCmd, err)
	}
	return nil
}

func buildCopy(b *buildState, ctx, src, dst string, add bool) error {
	full := filepath.Join(ctx, src)
	st, err := os.Stat(full)
	if err != nil {
		return fmt.Errorf("socker: COPY/ADD source %s not found in context", src)
	}
	dstPath := dst
	if !strings.HasPrefix(dstPath, "/") {
		wd := b.cfg.WorkingDir
		if wd == "" {
			wd = "/"
		}
		dstPath = strings.TrimSuffix(wd, "/") + "/" + dstPath
	}
	target := filepath.Join(b.rootfs, filepath.Clean("/"+dstPath))
	if st.IsDir() {
		return copyTree(full, target)
	}
	// file (or glob)
	matches, _ := filepath.Glob(full)
	if len(matches) == 0 {
		return fmt.Errorf("socker: no files match %s", src)
	}
	for _, m := range matches {
		fi, _ := os.Stat(m)
		base := filepath.Base(m)
		// dst dir detection: trailing slash or existing dir
		if strings.HasSuffix(dst, "/") || isDir(target) {
			os.MkdirAll(target, 0755)
			if err := copyOne(m, filepath.Join(target, base), fi); err != nil {
				return err
			}
		} else {
			os.MkdirAll(filepath.Dir(target), 0755)
			if len(matches) == 1 {
				if err := copyOne(m, target, fi); err != nil {
					return err
				}
			} else {
				os.MkdirAll(target, 0755)
				copyOne(m, filepath.Join(target, base), fi)
			}
		}
		if add && isTarGz(m) {
			// ADD auto-extracts archives at the destination
			extractInto(b.rootfs, target, m)
		}
	}
	return nil
}

func buildAddURL(b *buildState, url, dst string) error {
	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("socker: ADD url failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("socker: ADD url %s returned HTTP %d", url, resp.StatusCode)
	}
	dstPath := dst
	if !strings.HasPrefix(dstPath, "/") {
		wd := b.cfg.WorkingDir
		if wd == "" {
			wd = "/"
		}
		dstPath = strings.TrimSuffix(wd, "/") + "/" + dstPath
	}
	target := filepath.Join(b.rootfs, filepath.Clean("/"+dstPath))
	os.MkdirAll(filepath.Dir(target), 0755)
	f, err := os.Create(target)
	if err != nil {
		return err
	}
	defer f.Close()
	io.Copy(f, resp.Body)
	return nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isTarGz(p string) bool {
	return strings.HasSuffix(p, ".tar") || strings.HasSuffix(p, ".tar.gz") || strings.HasSuffix(p, ".tgz")
}

func copyOne(src, dst string, fi os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode()&0777)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

/* --------------------------- Sockerfile parse --------------------------- */

type sockerStep struct {
	instr string
	args  []string
	raw   string
}

// parseSockerfile handles line continuations, comments and the two
// instruction forms (shell form and JSON exec form).
func parseSockerfile(path string) ([]sockerStep, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var steps []sockerStep
	lines := strings.Split(string(data), "\n")
	i := 0
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		i++
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// continuations
		for strings.HasSuffix(line, "\\") && i < len(lines) {
			line = strings.TrimSuffix(line, "\\") + strings.TrimSpace(lines[i])
			i++
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		instr := strings.ToUpper(fields[0])
		rest := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
		var args []string
		if strings.HasPrefix(rest, "[") {
			args = parseJSONish(rest)
		} else {
			switch instr {
			case "CMD", "ENTRYPOINT", "HEALTHCHECK":
				if strings.HasPrefix(rest, "CMD ") {
					args = []string{"/bin/sh", "-c", strings.TrimSpace(strings.TrimPrefix(rest, "CMD "))}
				} else {
					args = []string{"/bin/sh", "-c", rest}
				}
			case "RUN":
				args = []string{rest}
			default:
				args = shellWords(rest)
			}
		}
		steps = append(steps, sockerStep{instr: instr, args: args, raw: line})
	}
	// HEALTHCHECK handling: convert "HEALTHCHECK CMD ..." to nothing for now
	var out []sockerStep
	for _, s := range steps {
		if s.instr == "HEALTHCHECK" {
			// HEALTHCHECK [--interval=30s] CMD|NONE rest
			rest := strings.Join(s.args, " ")
			if strings.Contains(rest, "NONE") {
				continue
			}
			idx := strings.Index(strings.ToUpper(rest), "CMD")
			if idx >= 0 {
				test := rest[idx+3:]
				test = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(test), "-SHELL"))
				steps2 := sockerStep{instr: "HEALTHCHECK-CMD", args: []string{strings.TrimSpace(test)}, raw: s.raw}
				out = append(out, steps2)
			}
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// parseJSONish parses ["a","b"] style exec form (lenient JSON).
func parseJSONish(s string) []string {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "]") {
		inner := strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
		var out []string
		var cur strings.Builder
		inQ := false
		esc := false
		for _, r := range inner {
			switch {
			case esc:
				cur.WriteRune(r)
				esc = false
			case r == '\\':
				esc = true
			case r == '"':
				inQ = !inQ
			case r == ',' && !inQ:
				if cur.Len() > 0 {
					out = append(out, strings.TrimSpace(cur.String()))
					cur.Reset()
				}
			default:
				cur.WriteRune(r)
			}
		}
		if cur.Len() > 0 {
			out = append(out, strings.TrimSpace(cur.String()))
		}
		return out
	}
	return shellWords(s)
}

// sortedKeys helper (unused now, kept for future label printing).
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var _ = time.Now

// extractInto extracts a tar/tar.gz archive over the rootfs (ADD semantics).
func extractInto(rootfs, destHint, archive string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(archive, ".gz") || strings.HasSuffix(archive, ".tgz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := strings.TrimPrefix(hdr.Name, "./")
		if clean == "" || clean == "." {
			continue
		}
		target := filepath.Join(rootfs, filepath.Clean("/"+clean))
		if hdr.Typeflag == tar.TypeDir {
			os.MkdirAll(target, os.FileMode(hdr.Mode)&0777)
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		os.MkdirAll(filepath.Dir(target), 0755)
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777)
		if err != nil {
			return err
		}
		io.Copy(out, tr)
		out.Close()
	}
}
