// Package engine builds and runs Socker containers on a rootless VPS using
// proot (userspace rootfs isolation), memlimit (memory watchdog), native CPU
// duty-cycling and ulimit-style rlimits (disk). Networking is userspace-only:
// containers share the host network stack and -p publishing is served by
// Socker's own TCP/UDP relay with an optional bind-shim for privileged ports.
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"socker/internal/store"
)

// ChainArgv assembles the full process chain for a container:
//
//	[memlimit LIMIT --] [cpulimit -l P -i --] [socker-rlimit ... --] proot ... -- cmd
//
// memlimit stays outermost so the memory watchdog is never throttled
// the CPU duty cycle. Returns (argv, shimPortsNeeded).
func ChainArgv(c *store.Container, argv []string) ([]string, error) {
	hc := &c.HostConfig
	chain, err := LimitChain(hc.Memory, hc.NanoCPUs, hc.CpuQuota, hc.CpuPeriod,
		hc.DiskBytes, hc.PidsLimit, hc.Ulimits)
	if err != nil {
		return nil, err
	}
	prootArgs, err := ProotArgs(store.ContRootfs(c.ID), c.User, c.WorkingDir, hc.Binds, argv)
	if err != nil {
		return nil, err
	}
	return append(chain, prootArgs...), nil
}

// ChainForRootfs builds a bare proot chain (no limits) - used by builds and
// health probes.
func ChainForRootfs(rootfs, user, workdir string, binds []string, argv []string) ([]string, error) {
	return ProotArgs(rootfs, user, workdir, binds, argv)
}

// LimitChain assembles the optional memlimit/cpulimit/rlimit prefix.
func LimitChain(memory, nanoCPUs, cpuQuota, cpuPeriod, diskBytes, pidsLimit int64, ulimits map[string]int64) ([]string, error) {
	var chain []string

	if memory > 0 {
		memlimit, err := store.Binary("memlimit")
		if err != nil {
			return nil, err
		}
		chain = append(chain,
			memlimit, "-g", "2",
			fmt.Sprintf("%dM", memory/(1024*1024)),
			"--")
	}

	// CPU quota is enforced by the supervisor's native duty-cycler
	// (cpuDutyLoop) rather than the standalone cpulimit binary: proot's
	// ptrace layer hides tracee CPU time and swallows SIGSTOP, so the
	// cpulimit accounting model breaks inside containers. The bundled
	// cpulimit binary stays available for direct (non-proot) use.

	rlimitArgs := []string{}
	if diskBytes > 0 {
		rlimitArgs = append(rlimitArgs, "--fsize="+strconv.FormatInt(diskBytes, 10))
	}
	if pidsLimit > 0 {
		rlimitArgs = append(rlimitArgs, "--nproc="+strconv.FormatInt(pidsLimit, 10))
	}
	if len(ulimits) > 0 {
		keys := make([]string, 0, len(ulimits))
		for k := range ulimits {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			rlimitArgs = append(rlimitArgs, "--"+k+"="+strconv.FormatInt(ulimits[k], 10))
		}
	}
	if len(rlimitArgs) > 0 {
		rlimit, err := store.Binary("socker-rlimit")
		if err != nil {
			return nil, err
		}
		chain = append(chain, rlimit)
		chain = append(chain, rlimitArgs...)
		chain = append(chain, "--")
	}
	return chain, nil
}

// ProotArgs assembles the proot invocation for a rootfs.
func ProotArgs(rootfs, user, workdir string, binds []string, argv []string) ([]string, error) {
	proot, err := store.Binary("proot")
	if err != nil {
		return nil, err
	}
	prootArgs := []string{proot, "-r", rootfs}
	if user != "" && user != "root" && user != "0" {
		uid, gid, err := resolveUser(rootfs, user)
		if err != nil {
			return nil, err
		}
		prootArgs = append(prootArgs, "-i", fmt.Sprintf("%d:%d", uid, gid))
	} else {
		prootArgs = append(prootArgs, "-0")
	}
	prootArgs = append(prootArgs, "-b", "/dev", "-b", "/proc", "-b", "/sys", "--kill-on-exit")
	for _, b := range binds {
		prootArgs = append(prootArgs, "-b", b)
	}
	wd := workdir
	if wd == "" {
		wd = "/"
	}
	prootArgs = append(prootArgs, "-w", wd)
	if len(argv) > 0 && strings.HasPrefix(argv[0], "-") {
		// proot has no end-of-options marker; shield leading-dash commands
		// with a shell trampoline (docker lets users override CMD with args
		// like --version).
		// busybox-safe trampoline: sh runs "$@" as a child command;
		// (busybox `exec "$@"` misparses dash-leading words, plain
		// command invocation does not).
		prootArgs = append(prootArgs, "/bin/sh", "-c", `"$@"`, "sh")
		prootArgs = append(prootArgs, argv...)
	} else {
		prootArgs = append(prootArgs, argv...)
	}
	return prootArgs, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// resolveUser maps "name", "uid", "name:gid" or "uid:gid" against the rootfs
// /etc/passwd (and /etc/group) — non-root cannot setuid, proot just fakes ids.
func resolveUser(rootfs, spec string) (int, int, error) {
	uid, gid := 0, 0
	name := spec
	if i := strings.Index(spec, ":"); i >= 0 {
		name = spec[:i]
		if g, err := strconv.Atoi(spec[i+1:]); err == nil {
			gid = g
		} else {
			g2, err := lookupGroup(rootfs, spec[i+1:])
			if err != nil {
				return 0, 0, fmt.Errorf("socker: unknown group %s", spec[i+1:])
			}
			gid = g2
		}
	}
	if n, err := strconv.Atoi(name); err == nil {
		uid = n
		if strings.Index(spec, ":") < 0 {
			gid = n
		}
		return uid, gid, nil
	}
	u, g, err := lookupUser(rootfs, name)
	if err != nil {
		return 0, 0, fmt.Errorf("socker: unable to find user %s: %v", name, err)
	}
	if strings.Index(spec, ":") < 0 {
		gid = g
	}
	return u, gid, nil
}

func lookupUser(rootfs, name string) (int, int, error) {
	data, err := os.ReadFile(filepath.Join(rootfs, "etc", "passwd"))
	if err != nil {
		return 0, 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 3 && f[0] == name {
			u, _ := strconv.Atoi(f[2])
			g, _ := strconv.Atoi(f[3])
			return u, g, nil
		}
	}
	return 0, 0, fmt.Errorf("not in passwd")
}

func lookupGroup(rootfs, name string) (int, error) {
	data, err := os.ReadFile(filepath.Join(rootfs, "etc", "group"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 3 && f[0] == name {
			return strconv.Atoi(f[2])
		}
	}
	return 0, fmt.Errorf("not in group")
}

// ResolvedPorts computes target ports + shim flags from PortBindings.
// Privileged container ports (<1024) are remapped to +10000 and enforced
// inside via the bind-shim; the relay targets the remapped port.
func ResolvedPorts(bindings []store.PortBinding) []store.PortBinding {
	out := make([]store.PortBinding, 0, len(bindings))
	for _, b := range bindings {
		b.Shim = b.ContPort > 0 && b.ContPort < 1024
		if b.Shim {
			b.TargetPort = b.ContPort + 10000
		} else {
			b.TargetPort = b.ContPort
		}
		out = append(out, b)
	}
	return out
}

// ContainerEnv builds the environment for the container process (docker-like).
func ContainerEnv(c *store.Container) []string {
	env := []string{}
	add := func(kv string) {
		k := strings.SplitN(kv, "=", 2)[0]
		for i, e := range env {
			if strings.SplitN(e, "=", 2)[0] == k {
				env[i] = kv
				return
			}
		}
		env = append(env, kv)
	}
	if c.ConfigObj.Env != nil {
		env = append(env, c.ConfigObj.Env...)
	}
	add("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	add("HOME=/root")
	add("HOSTNAME=" + c.Hostname)
	for _, e := range c.Env {
		if e != "" {
			add(e)
		}
	}
	add("SOCKER_CONTAINER=" + c.ID)
	add("SOCKER_HOSTNAME=" + c.Hostname)
	add("SOCKER_IMAGE=" + c.Image)
	var tcpOne *store.PortBinding
	for _, b := range c.NetworkSettings.Ports {
		if b.Proto == "tcp" {
			if tcpOne == nil {
				tcpOne = &b
			} else {
				tcpOne = nil // multiple: no default PORT
			}
			add(fmt.Sprintf("SOCKER_PORT_%d_TCP=tcp://127.0.0.1:%d", b.ContPort, b.TargetPort))
			add(fmt.Sprintf("SOCKER_PORT_%d_TCP_PROTO=tcp", b.ContPort))
		}
	}
	if tcpOne != nil {
		add(fmt.Sprintf("PORT=%d", tcpOne.TargetPort))
	}

	shimPairs := []string{}
	for _, b := range c.NetworkSettings.Ports {
		if b.Shim {
			shimPairs = append(shimPairs, fmt.Sprintf("%d:%d", b.ContPort, b.TargetPort))
		}
	}
	if len(shimPairs) > 0 {
		if shim := store.ShimPath(); shim != "" {
			add("LD_PRELOAD=/socker/shim/socker-bind-shim.so")
			add("SOCKER_SHIM_PORTS=" + strings.Join(shimPairs, ","))
		}
	}
	return env
}

// WriteEtcFiles materializes docker-like /etc files inside the container rootfs.
func WriteEtcFiles(c *store.Container) error {
	rootfs := store.ContRootfs(c.ID)
	etc := filepath.Join(rootfs, "etc")
	if err := os.MkdirAll(etc, 0755); err != nil {
		return err
	}
	host := c.Hostname
	os.WriteFile(filepath.Join(etc, "hostname"), []byte(host+"\n"), 0644)
	hosts := "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\nfe00::0\tip6-localnet\nff00::0\tip6-mcastprefix\nff02::1\tip6-allnodes\nff02::2\tip6-allrouters\n"
	hosts += fmt.Sprintf("127.0.0.1\t%s\n", host)
	for _, eh := range c.HostConfig.ExtraHosts {
		p := strings.SplitN(eh, ":", 2)
		if len(p) == 2 {
			hosts += fmt.Sprintf("%s\t%s\n", p[1], p[0])
		}
	}
	os.WriteFile(filepath.Join(etc, "hosts"), []byte(hosts), 0644)
	if data, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		os.WriteFile(filepath.Join(etc, "resolv.conf"), data, 0644)
	}
	return nil
}

// InstallShim copies the bind-shim .so into the container rootfs so the
// container's own dynamic loader can LD_PRELOAD it.
func InstallShim(c *store.Container) error {
	shim := store.ShimPath()
	if _, err := os.Stat(shim); err != nil {
		return nil // not installed: privileged-port remap unavailable
	}
	dst := filepath.Join(store.ContRootfs(c.ID), "socker", "shim")
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	data, err := os.ReadFile(shim)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dst, "socker-bind-shim.so"), data, 0755)
}
