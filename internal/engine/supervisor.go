package engine

// supervisor.go — the per-container keeper process (`socker supervisor ID`).
//
// One supervisor runs per detached container. It:
//   - spawns the limit chain (memlimit -> cpulimit -> socker-rlimit -> proot)
//     in its own session and records Sid/Pgid
//   - starts/kills the userspace port relay
//   - applies restart policies (no|on-failure|always|unless-stopped)
//   - enforces the total-disk watchdog (du-based, ulimit -f covers per-file)
//   - runs HEALTHCHECK probes and updates State.Health
//   - writes exit state + events, auto-removes with --rm
//
// No root, no systemd: the supervisor is just a small daemonized process.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"socker/internal/store"
)

// RunSupervisor is the `socker supervisor <id>` entrypoint. Runs until the
// container reaches a final state.
func RunSupervisor(id string) error {
	c, err := store.LoadContainer(id)
	if err != nil {
		return err
	}
	stopFile := filepath.Join(store.ContainerDir(c.ID), ".stop-requested")
	os.Remove(stopFile) // leftover from previous run? no — remove stale

	for attempt := 0; ; attempt++ {
		// reload config each attempt (update cmd may have edited it)
		c, err = store.LoadContainer(c.ID)
		if err != nil {
			return err
		}

		// stop requested before start?
		if _, err := os.Stat(stopFile); err == nil {
			os.Remove(stopFile)
			break
		}

		code, oom, disk, _, err := runOnce(c)
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")

		// reload in case health/watchdog wrote state
		c, _ = store.LoadContainer(c.ID)
		c.State.Pid, c.State.Sid, c.State.Pgid = 0, 0, 0
		c.State.Running = false
		c.State.Paused = false
		c.State.Restarting = false
		c.State.ExitCode = code
		c.State.OOMKilled = oom
		c.State.DiskKilled = disk
		c.State.FinishedAt = now
		if err != nil {
			c.State.Error = err.Error()
		}
		if oom {
			c.State.Status = "exited"
			store.EmitEvent("oom", c.ID, c.Image)
		}
		c.State.Status = "exited"
		store.SaveContainer(c)

		if code == 137 && !oom {
			// SIGKILL'd by user (`socker kill`) or externally: not OOM
		}
		store.EmitEvent("die", c.ID, c.Image)

		// restart policy
		pol := c.Restart.Policy
		stopReq := false
		if _, err := os.Stat(stopFile); err == nil {
			os.Remove(stopFile)
			stopReq = true
		}
		shouldRestart := false
		switch pol {
		case "always", "unless-stopped":
			shouldRestart = !stopReq
		case "on-failure":
			shouldRestart = !stopReq && code != 0 && (c.Restart.MaxRetry == 0 || attempt < c.Restart.MaxRetry)
		}
		if !shouldRestart {
			break
		}
		c, _ = store.LoadContainer(c.ID)
		c.Restart.Attempts = attempt + 1
		c.State.Status = "restarting"
		c.State.Restarting = true
		c.State.StartedAt = ""
		store.SaveContainer(c)
		store.EmitEvent("restart", c.ID, c.Image)
		time.Sleep(500 * time.Millisecond)
	}

	// final cleanup
	c, _ = store.LoadContainer(c.ID)
	if c != nil && c.HostConfig.AutoRemove {
		os.RemoveAll(store.ContainerDir(c.ID))
		store.EmitEvent("destroy", c.ID, c.Image)
	}
	return nil
}

// runOnce starts the chain once and blocks until it exits.
// Returns (exitCode, oomKilled, diskKilled, sessionId, error).
func runOnce(c *store.Container) (int, bool, bool, int, error) {
	argv := finalArgv(c)
	if len(argv) == 0 {
		return 0, false, false, 0, fmt.Errorf("socker: no command to run")
	}
	chain, err := ChainArgv(c, argv)
	if err != nil {
		return 0, false, false, 0, err
	}

	// health status reset
	c, _ = store.LoadContainer(c.ID)
	if c.HostConfig.Healthcheck != nil {
		c.State.Health.Status = "starting"
		c.State.Health.FailingStreak = 0
		store.SaveContainer(c)
	}

	// start relay first so published ports are ready
	_, relayCloser := startRelay(c)
	defer relayCloser()

	logPath := store.ContLog(c.ID)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return 0, false, false, 0, err
	}
	defer logFile.Close()

	var w io.Writer = logFile
	var closer func()
	if c.HostConfig.LogTimestamps {
		w, closer = timestampWriter(logFile)
		defer closer()
	}

	cmd := exec.Command(chain[0], chain[1:]...)
	cmd.Env = ContainerEnv(c)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, false, false, 0, fmt.Errorf("socker: failed to start container: %v", err)
	}

	sid := cmd.Process.Pid
	pgid := sid
	if strings.Contains(chain[0], "memlimit") {
		// memlimit puts its direct child in a new process group
		if child := FirstChild(sid, 8*time.Second); child > 0 {
			pgid = PgidOf(child)
			if pgid <= 0 {
				pgid = child
			}
		}
	}

	// record running state (preserve Path/Args from create time)
	path0, args0 := c.Path, c.Args
	c, _ = store.LoadContainer(c.ID)
	if c.Path == "" {
		c.Path, c.Args = path0, args0
	}
	c.State.Sid = sid
	c.State.Pgid = pgid
	c.State.Pid = sid
	c.State.Running = true
	c.State.Status = "running"
	c.State.Paused = false
	c.State.OOMKilled = false
	c.State.DiskKilled = false
	c.State.ExitCode = 0
	c.State.Error = ""
	if c.State.StartedAt == "" {
		c.State.StartedAt = store.NowRFC3339()
	}
	store.SaveContainer(c)
	store.EmitEvent("start", c.ID, c.Image)

	// background watchers
	watchDone := make(chan struct{})
	go diskWatchdog(c.ID, pgid, sid, watchDone)
	if c.HostConfig.NanoCPUs > 0 || c.HostConfig.CpuQuota > 0 {
		go cpuDutyLoop(c.ID, sid, c.HostConfig.NanoCPUs, c.HostConfig.CpuQuota, c.HostConfig.CpuPeriod, watchDone)
	}
	var healthStop chan struct{}
	if c.HostConfig.Healthcheck != nil {
		healthStop = make(chan struct{})
		go healthLoop(c.ID, healthStop)
	}

	err = cmd.Wait()
	close(watchDone)
	if healthStop != nil {
		close(healthStop)
	}

	code := 0
	oom := false
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
				if ws.Signaled() {
					code = 128 + int(ws.Signal())
				}
			}
		} else {
			code = 126
		}
	}

	// OOM detection: memlimit kills the group with SIGKILL and prints a
	// marker into the log; exit 137 + marker => OOMKilled.
	if code == 137 {
		if data, e := os.ReadFile(logPath); e == nil {
			if strings.Contains(string(data[len(data)-min(2048, len(data)):]),
				"memory limit") {
				oom = true
			}
		}
	}

	// make sure nothing survived (memlimit normally reaps the group)
	KillSession(sid, syscall.SIGKILL)
	WaitGone(sid, 3*time.Second)

	// relay down
	if relayCloser != nil {
		relayCloser()
	}
	return code, oom, false, sid, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// finalArgv resolves Entrypoint+Cmd docker-style from the container state.
func finalArgv(c *store.Container) []string {
	var ep, cmd []string
	if len(c.HostConfig.Entrypoint) > 0 {
		ep = c.HostConfig.Entrypoint
	} else if len(c.ConfigObj.Entrypoint) > 0 {
		ep = c.ConfigObj.Entrypoint
	}
	if len(c.Cmd) > 0 {
		cmd = c.Cmd
	} else if len(ep) == 0 && len(c.ConfigObj.Cmd) > 0 {
		cmd = c.ConfigObj.Cmd
	}
	out := append([]string{}, ep...)
	out = append(out, cmd...)
	if len(out) == 0 {
		out = []string{"/bin/sh"}
	}
	// Path/Args for inspect
	c.Path = out[0]
	c.Args = out[1:]
	return out
}

// startRelay spawns `socker relay` if the container publishes ports.
// Returns the relay pid-file path ("" if none) and a cleanup func.
func startRelay(c *store.Container) (string, func()) {
	if len(c.NetworkSettings.Ports) == 0 {
		return "", func() {}
	}
	rc := RelayConfig{Container: c.ID}
	for _, b := range c.NetworkSettings.Ports {
		rc.Bindings = append(rc.Bindings, store_Port{
			Proto: b.Proto, HostIP: b.HostIP, HostPort: b.HostPort, TargetPort: b.TargetPort,
		})
	}
	cfgPath := filepath.Join(store.ContainerDir(c.ID), "relay.json")
	data, _ := json.Marshal(rc)
	if err := os.WriteFile(cfgPath, data, 0644); err != nil {
		return "", func() {}
	}
	self, err := os.Executable()
	if err != nil {
		return "", func() {}
	}
	cmd := exec.Command(self, "relay", "--config", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = nil, nil
	rl, _ := os.OpenFile(filepath.Join(store.ContainerDir(c.ID), "relay.log"),
		os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if rl != nil {
		cmd.Stdout, cmd.Stderr = rl, rl
		defer rl.Close()
	}
	if err := cmd.Start(); err != nil {
		return "", func() {}
	}
	pidFile := filepath.Join(store.ContainerDir(c.ID), "relay.pid")
	relayPid := cmd.Process.Pid
	os.WriteFile(pidFile, []byte(strconv.Itoa(relayPid)), 0644)
	go cmd.Wait()
	cleanup := func() {
		syscall.Kill(relayPid, syscall.SIGTERM)
		os.Remove(pidFile)
		os.Remove(cfgPath) // relay exits when config disappears
	}
	return pidFile, cleanup
}

// diskWatchdog enforces the total container size (rootfs+log) when
// DiskBytes is set: docker-parity disk quota beyond ulimit -f's per-file cap.
func diskWatchdog(id string, pgid, sid int, done <-chan struct{}) {
	if pgid <= 0 && sid <= 0 {
		return
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			c, err := store.LoadContainer(id)
			if err != nil || c.HostConfig.DiskBytes <= 0 {
				continue
			}
			var total int64
			filepath.Walk(store.ContainerDir(id), func(p string, fi os.FileInfo, err error) error {
				if err == nil && fi.Mode().IsRegular() {
					total += fi.Size()
				}
				return nil
			})
			if total > c.HostConfig.DiskBytes {
				// docker-like: writes that exceed the quota fail; we stop the
				// container and mark it.
				c, _ = store.LoadContainer(id)
				c.State.DiskKilled = true
				store.SaveContainer(c)
				KillGroup(pgid, syscall.SIGTERM)
				KillSession(sid, syscall.SIGTERM)
				store.EmitEvent("disk-limit-exceeded", id, c.Image)
				return
			}
		}
	}
}

// healthLoop runs docker-style HEALTHCHECK probes.
func healthLoop(id string, done <-chan struct{}) {
	c, err := store.LoadContainer(id)
	if err != nil || c.HostConfig.Healthcheck == nil {
		return
	}
	hc := c.HostConfig.Healthcheck
	interval := hc.Interval
	if interval <= 0 {
		interval = 30
	}
	timeout := hc.Timeout
	if timeout <= 0 {
		timeout = 30
	}
	retries := hc.Retries
	if retries <= 0 {
		retries = 3
	}
	startPeriod := hc.StartPeriod
	deadline := time.Now().Add(time.Duration(startPeriod) * time.Second)

	for {
		select {
		case <-done:
			return
		case <-time.After(time.Duration(interval) * time.Second):
		}
		c, err := store.LoadContainer(id)
		if err != nil || !c.State.Running {
			return
		}
		exit, out := runHealthProbe(c, hc, timeout)
		start := time.Now().UTC().Format(time.RFC3339)
		probe := store.HealthProbe{
			Start:    time.Now().UTC(),
			End:      time.Now().UTC(),
			ExitCode: exit,
			Output:   out,
		}
		_ = start
		healthy := exit == 0
		c, _ = store.LoadContainer(id)
		h := &c.State.Health
		h.Log = append(h.Log, probe)
		if len(h.Log) > 5 {
			h.Log = h.Log[len(h.Log)-5:]
		}
		if healthy {
			h.FailingStreak = 0
			h.Status = "healthy"
		} else {
			if time.Now().Before(deadline) && h.Status == "starting" {
				// still in start period: do not count failures
			} else {
				h.FailingStreak++
				if h.FailingStreak >= retries {
					h.Status = "unhealthy"
				}
			}
		}
		store.SaveContainer(c)
		if h.Status == "healthy" || h.Status == "unhealthy" {
			store.EmitEvent("health_status: "+h.Status, id, c.Image)
		}
	}
}

func runHealthProbe(c *store.Container, hc *store.HealthConfig, timeoutSec int) (int, string) {
	if len(hc.Test) == 0 {
		return 0, ""
	}
	if hc.Test[0] == "NONE" {
		return 0, ""
	}
	var argv []string
	switch hc.Test[0] {
	case "CMD-SHELL":
		if len(hc.Test) >= 2 {
			argv = []string{"/bin/sh", "-c", hc.Test[1]}
		} else {
			return 0, ""
		}
	case "CMD":
		argv = hc.Test[1:]
	default:
		argv = hc.Test
	}
	chain, err := ChainArgv(c, argv)
	if err != nil {
		return 1, err.Error()
	}
	cmd := exec.Command(chain[0], chain[1:]...)
	cmd.Env = ContainerEnv(c)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), strings.TrimSpace(string(out))
		}
		return 1, strings.TrimSpace(string(out))
	}
	return 0, strings.TrimSpace(string(out))
}

func timestampWriter(w io.Writer) (io.Writer, func()) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 0, 8192)
		tmp := make([]byte, 8192)
		flush := func(final bool) {
			if len(buf) == 0 {
				return
			}
			lines := strings.SplitAfter(string(buf), "\n")
			buf = buf[:0]
			for _, line := range lines {
				if line == "" {
					continue
				}
				ts := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
				if strings.HasSuffix(line, "\n") {
					fmt.Fprintf(w, "%s %s", ts, line)
				} else if final {
					fmt.Fprintf(w, "%s %s\n", ts, line)
				} else {
					buf = append(buf, line...)
				}
			}
		}
		for {
			n, err := pr.Read(tmp)
			if n > 0 {
				buf = append(buf, tmp[:n]...)
				flush(false)
			}
			if err != nil {
				flush(true)
				close(done)
				return
			}
		}
	}()
	return pw, func() { pw.Close(); <-done }
}

// StartRelayPublic exposes relay spawning to the CLI foreground path.
func StartRelayPublic(c *store.Container) (string, func()) {
	return startRelay(c)
}

// cpuDutyLoop enforces --cpus for containers: the cpulimit algorithm
// (SIGSTOP/SIGCONT duty cycling) applied to the proot tracer. Stopping proot
// freezes every syscall-bound tracee at its next syscall, which throttles
// real workloads precisely; pure no-syscall busy loops are the documented
// exception (inherent to ptrace-based rootless isolation).
func cpuDutyLoop(id string, sid int, nanoCPUs, cpuQuota, cpuPeriod int64, done <-chan struct{}) {
	pct := 0.0
	if nanoCPUs > 0 {
		pct = float64(nanoCPUs) / 1e7 // cpus*100, percent of one core
	} else if cpuQuota > 0 && cpuPeriod > 0 {
		pct = float64(cpuQuota) * 100 / float64(cpuPeriod)
	}
	if pct <= 0 {
		return
	}
	if pct > 200 {
		pct = 200
	}
	prootPid := findProotPid(sid)
	if prootPid <= 0 {
		return
	}
	const hz = 100.0                 // _SC_CLK_TCK on Linux
	window := 500 * time.Millisecond // control period
	target := pct / 100.0 * hz       // jiffies allowed per second
	last := sessionJiffies(sid)
	for {
		select {
		case <-done:
			return
		case <-time.After(window):
		}
		cur := sessionJiffies(sid)
		delta := cur - last
		last = cur
		allowed := target * window.Seconds()
		if delta <= uint64(allowed*1.10)+1 {
			continue // within budget (10% tolerance)
		}
		// over budget: stop proot for the proportional remainder
		stopFor := time.Duration(float64(window) * (1 - allowed/float64(delta)))
		if stopFor > window*90/100 {
			stopFor = window * 90 / 100
		}
		if stopFor < 20*time.Millisecond {
			continue
		}
		syscall.Kill(prootPid, syscall.SIGSTOP)
		select {
		case <-done:
			syscall.Kill(prootPid, syscall.SIGCONT)
			return
		case <-time.After(stopFor):
		}
		syscall.Kill(prootPid, syscall.SIGCONT)
	}
}

// sessionJiffies sums utime+stime of every live session member.
func sessionJiffies(sid int) uint64 {
	var total uint64
	for _, pid := range SessionMembers(sid) {
		total += procTicksOf(pid)
	}
	return total
}

func procTicksOf(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(data)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+2:])
	if len(f) < 13 {
		return 0
	}
	ut, _ := strconv.ParseUint(f[11], 10, 64)
	st, _ := strconv.ParseUint(f[12], 10, 64)
	return ut + st
}

// findProotPid scans the session for the proot tracer process.
func findProotPid(sid int) int {
	needle := "proot"
	for _, pid := range SessionMembers(sid) {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		c := string(cmdline)
		if strings.Contains(c, needle) && strings.HasPrefix(c, "/") {
			// match the bundled proot specifically (first argv starts with /)
			return pid
		}
	}
	return 0
}
