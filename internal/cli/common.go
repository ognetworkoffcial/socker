package cli

// common.go — shared helpers: container creation from images, rootfs copy,
// image resolution (local first, hub fallback).

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"

	"socker/internal/registry"
	"socker/internal/store"
)

// resolveImage returns the stored image, pulling from the hub when missing.
func resolveImage(ref string, quiet bool) (*store.Image, error) {
	full, err := registry.NormalizeRef(ref)
	if err != nil {
		// maybe it is a local-only name (built/imported without namespace)
		if img, e := store.LoadImage(ref); e == nil {
			return img, nil
		}
		return nil, err
	}
	if img, err := store.LoadImage(full); err == nil {
		return img, nil
	}
	// docker-like: "Unable to find image locally — pulling"
	fmt.Fprintf(os.Stderr, "Unable to find image '%s' locally\n", ref)
	img, err := pullImage(full, quiet)
	if err != nil {
		return nil, err
	}
	return img, nil
}

// copyRootfs materializes the container rootfs from the image store.
func copyRootfs(imageDir, cid string) error {
	src := filepath.Join(imageDir, "rootfs")
	dst := store.ContRootfs(cid)
	return copyTree(src, dst)
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case fi.IsDir():
			return os.MkdirAll(target, fi.Mode()&0777)
		case fi.Mode()&os.ModeSymlink != 0:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			link, _ := os.Readlink(p)
			os.Remove(target)
			return os.Symlink(link, target)
		case fi.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode()&0777)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, in)
			out.Close()
			return err
		default:
			return nil
		}
	})
}

// buildPorts parses -p values into PortBindings. Accepted forms:
//
//	8080:80 | 0.0.0.0:8080:80 | 8080:80/udp | 80 (random host port)
func buildPorts(list []string, publishAll bool, exposed map[string]struct{}) ([]store.PortBinding, []string, error) {
	var out []store.PortBinding
	var warnings []string
	for _, spec := range list {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		proto := "tcp"
		if i := strings.Index(spec, "/"); i >= 0 {
			proto = strings.ToLower(spec[i+1:])
			if proto != "tcp" && proto != "udp" {
				return nil, nil, fmt.Errorf("socker: invalid protocol %q in -p %s (tcp|udp)", proto, spec)
			}
			spec = spec[:i]
		}
		parts := strings.Split(spec, ":")
		hostIP := ""
		hostStr, contStr := "", ""
		switch len(parts) {
		case 1:
			hostStr, contStr = "", parts[0]
		case 2:
			hostStr, contStr = parts[0], parts[1]
		case 3:
			hostIP, hostStr, contStr = parts[0], parts[1], parts[2]
		default:
			return nil, nil, fmt.Errorf("socker: invalid port mapping %q", spec)
		}
		hostPort := 0
		if hostStr != "" {
			h, err := atoiSafe(hostStr)
			if err != nil || h < 1 || h > 65535 {
				return nil, nil, fmt.Errorf("socker: invalid host port %q", hostStr)
			}
			hostPort = h
		}
		contPort, err := atoiSafe(contStr)
		if err != nil || contPort < 1 || contPort > 65535 {
			return nil, nil, fmt.Errorf("socker: invalid container port %q", contStr)
		}
		if hostPort > 0 && hostPort < 1024 {
			warnings = append(warnings,
				fmt.Sprintf("WARNING: host port %d is privileged — on a rootless VPS only ports >= 1024 can be bound by your user; the relay will fail unless you are allowed to bind it.", hostPort))
		}
		if contPort < 1024 {
			warnings = append(warnings,
				fmt.Sprintf("NOTE: container port %d is privileged; Socker remaps it to %d inside the container via the userspace bind-shim (dynamic binaries only) and publishes host %d -> that port.", contPort, contPort+10000, hostPort))
		}
		out = append(out, store.PortBinding{
			Proto: proto, HostIP: hostIP, HostPort: hostPort, ContPort: contPort,
		})
	}
	if publishAll {
		for p := range exposed {
			proto, port := parseExposed(p)
			if port > 0 {
				out = append(out, store.PortBinding{Proto: proto, ContPort: port})
			}
		}
	}
	// auto-assign free host ports
	for i := range out {
		if out[i].HostPort == 0 {
			p, err := freePort()
			if err != nil {
				return nil, nil, err
			}
			out[i].HostPort = p
		}
		if out[i].HostIP == "" {
			out[i].HostIP = "0.0.0.0"
		}
	}
	return out, warnings, nil
}

func parseExposed(s string) (string, int) {
	proto := "tcp"
	if i := strings.Index(s, "/"); i >= 0 {
		proto = strings.ToLower(s[i+1:])
		s = s[:i]
	}
	p, err := atoiSafe(s)
	if err != nil {
		return proto, 0
	}
	return proto, p
}

func atoiSafe(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// parseEnvLines parses KEY=VAL lines for -e/--env-file.
func parseEnvLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	return out
}

// containerFromArgs builds a Container ready to start (shared by run/create).
type runOptions struct {
	imageRef    string
	name        string
	hostname    string
	env         []string
	envFiles    []string
	binds       []string
	ports       []string
	entrypoint  string
	cmd         []string
	workdir     string
	user        string
	memory      string
	cpus        string
	cpuQuota    string
	cpuPeriod   string
	disk        string
	storageOpt  string
	pids        string
	ulimits     []string
	labels      []string
	restart     string
	maxRetry    int
	network     string
	killSig     string
	stopTimeout int
	extraHosts  []string
	detach      bool
	interactive bool
	tty         bool
	rm          bool
	privileged  bool
	publishAll  bool
	logTS       bool
	health      string
	healthInt   string
	healthTO    string
	healthStart string
	healthRetry string
}

func containerFromImage(img *store.Image, o runOptions, cid string) (*store.Container, []string, error) {
	c := &store.Container{
		ID:         cid,
		Created:    store.NowRFC3339(),
		Image:      img.Name,
		ImageID:    img.ID,
		ImageDir:   store.ImageDir(img.Name),
		WorkingDir: o.workdir,
		User:       o.user,
		Env:        o.env,
	}
	c.Name = o.name
	c.Hostname = o.hostname
	if c.Hostname == "" {
		c.Hostname = cid[:12]
	}
	if o.name != "" {
		// docker-like name conflict check
		if _, err := store.LoadContainer(o.name); err == nil {
			return nil, nil, fmt.Errorf("socker: Conflict. The container name %q is already in use", o.name)
		}
	}
	if c.WorkingDir == "" {
		c.WorkingDir = img.Config.WorkingDir
	}
	if c.WorkingDir == "" {
		c.WorkingDir = "/"
	}
	if c.User == "" {
		c.User = img.Config.User
	}

	// env: image env + -e + env files
	env := append([]string{}, img.Config.Env...)
	env = append(env, parseEnvLines(o.env)...)
	env = append(env, parseEnvLines(o.envFiles)...)
	c.Env = env

	// entrypoint/cmd resolution
	ep := img.Config.Entrypoint
	if o.entrypoint != "" {
		if o.entrypoint == "''" || o.entrypoint == `""` {
			ep = nil
		} else {
			ep = shellWords(o.entrypoint)
		}
	}
	if len(ep) > 0 {
		c.HostConfig.Entrypoint = ep
	}
	if len(o.cmd) > 0 {
		c.Cmd = o.cmd
	} else {
		c.Cmd = img.Config.Cmd
	}

	// labels
	if len(img.Config.Labels) > 0 {
		c.Labels = map[string]string{}
		for k, v := range img.Config.Labels {
			c.Labels[k] = v
		}
	}
	for _, l := range o.labels {
		p := strings.SplitN(l, "=", 2)
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		if len(p) == 2 {
			c.Labels[p[0]] = p[1]
		} else {
			c.Labels[p[0]] = ""
		}
	}

	// exposed ports
	if len(img.Config.ExposedPorts) > 0 {
		c.Exposed = map[string]struct{}{}
		for k := range img.Config.ExposedPorts {
			c.Exposed[k] = struct{}{}
		}
	}

	hc := &c.HostConfig
	hc.AutoRemove = o.rm
	hc.Privileged = o.privileged
	hc.PublishAll = o.publishAll
	hc.LogTimestamps = o.logTS
	hc.Network = o.network
	if o.killSig != "" {
		hc.StopSignal = o.killSig
	} else if img.Config.StopSignal != "" {
		hc.StopSignal = img.Config.StopSignal
	} else {
		hc.StopSignal = "SIGTERM"
	}
	hc.StopTimeout = o.stopTimeout
	hc.ExtraHosts = o.extraHosts
	hc.Binds = o.binds

	// limits
	var warns []string
	if o.memory != "" {
		b, err := unitsRAMInBytes(o.memory)
		if err != nil {
			return nil, nil, fmt.Errorf("socker: invalid --memory %q", o.memory)
		}
		hc.Memory = b
	}
	if o.cpus != "" {
		f, err := atof(o.cpus)
		if err != nil || f <= 0 {
			return nil, nil, fmt.Errorf("socker: invalid --cpus %q (example: 0.5, 1, 2)", o.cpus)
		}
		hc.NanoCPUs = int64(f * 1e9)
	}
	if o.cpuQuota != "" {
		q, err := atoiSafe(strings.TrimSuffix(o.cpuQuota, "us"))
		if err != nil {
			return nil, nil, fmt.Errorf("socker: invalid --cpu-quota")
		}
		hc.CpuQuota = int64(q)
		period := o.cpuPeriod
		if period == "" {
			period = "100000"
		}
		pn, _ := atoiSafe(period)
		hc.CpuPeriod = int64(pn)
	}
	disk := o.disk
	if disk == "" && o.storageOpt != "" {
		// docker parity: --storage-opt size=5g
		kv := strings.SplitN(o.storageOpt, "=", 2)
		if len(kv) == 2 && kv[0] == "size" {
			disk = kv[1]
		}
	}
	if disk != "" {
		b, err := unitsRAMInBytes(disk)
		if err != nil {
			return nil, nil, fmt.Errorf("socker: invalid --disk %q (example: 5g)", disk)
		}
		hc.DiskBytes = b
		warns = append(warns,
			fmt.Sprintf("NOTE: disk limit %s enforced via ulimit -f (RLIMIT_FSIZE, per-file cap) plus a total-usage watchdog; ulimit semantics on a rootless VPS.", unitsHumanSize(b)))
	}
	if o.pids != "" {
		p, err := atoiSafe(o.pids)
		if err != nil {
			return nil, nil, fmt.Errorf("socker: invalid --pids-limit")
		}
		hc.PidsLimit = int64(p)
		warns = append(warns,
			"NOTE: --pids-limit uses ulimit -u (RLIMIT_NPROC) which applies to your whole user account on this VPS, not just this container.")
	}
	if len(o.ulimits) > 0 {
		hc.Ulimits = map[string]int64{}
		for _, u := range o.ulimits {
			kv := strings.SplitN(u, "=", 2)
			if len(kv) != 2 {
				return nil, nil, fmt.Errorf("socker: invalid --ulimit %q (expected name=value, e.g. nofile=1024)", u)
			}
			b, err := unitsRAMInBytes(kv[1])
			if err != nil {
				return nil, nil, fmt.Errorf("socker: invalid --ulimit %q", u)
			}
			hc.Ulimits[strings.ToLower(kv[0])] = b
		}
	}

	// ports
	bindings, pw, err := buildPorts(o.ports, o.publishAll, img.Config.ExposedPorts)
	if err != nil {
		return nil, nil, err
	}
	warns = append(warns, pw...)
	hc.PortBindings = bindings
	c.NetworkSettings.Ports = engineResolvedPorts(bindings)

	// restart policy
	if o.restart != "" {
		pol := o.restart
		max := 0
		if i := strings.Index(pol, ":"); i >= 0 {
			max, _ = atoiSafe(pol[i+1:])
			pol = pol[:i]
		}
		switch pol {
		case "no", "always", "unless-stopped", "on-failure":
		default:
			return nil, nil, fmt.Errorf("socker: invalid --restart %q (no|always|unless-stopped|on-failure[:N])", o.restart)
		}
		c.Restart.Policy = pol
		c.Restart.MaxRetry = max
	}

	// healthcheck
	if o.health != "" {
		var test []string
		if strings.HasPrefix(o.health, "CMD ") || strings.HasPrefix(o.health, "CMD-SHELL ") || o.health == "NONE" {
			test = strings.Fields(o.health)
			if strings.HasPrefix(o.health, "CMD-SHELL ") {
				test = []string{"CMD-SHELL", strings.TrimPrefix(o.health, "CMD-SHELL ")}
			} else if strings.HasPrefix(o.health, "CMD ") {
				test = append([]string{"CMD"}, shellWords(strings.TrimPrefix(o.health, "CMD "))...)
			}
		} else {
			test = []string{"CMD-SHELL", o.health}
		}
		h := &store.HealthConfig{Test: test}
		if o.healthInt != "" {
			h.Interval, _ = unitsSeconds(o.healthInt)
		}
		if o.healthTO != "" {
			h.Timeout, _ = unitsSeconds(o.healthTO)
		}
		if o.healthStart != "" {
			h.StartPeriod, _ = unitsSeconds(o.healthStart)
		}
		if o.healthRetry != "" {
			h.Retries, _ = atoiSafe(o.healthRetry)
		}
		hc.Healthcheck = h
	}

	// snapshot merged config (for inspect)
	c.ConfigObj = img.Config
	if len(ep) > 0 {
		c.ConfigObj.Entrypoint = ep
	}
	if len(o.cmd) > 0 {
		c.ConfigObj.Cmd = o.cmd
	}
	return c, warns, nil
}
