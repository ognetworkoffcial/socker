package cli

// run.go — docker lifecycle: run, create, start, exec, attach, stop, kill,
// restart, pause, unpause, rm, rename, update, wait.

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"socker/internal/engine"
	"socker/internal/registry"
	"socker/internal/store"
)

func specRun() spec {
	return spec{
		"name": {kindValue}, "hostname": {kindValue}, "h": {kindValue},
		"d": {kindBool}, "detach": {kindBool},
		"i": {kindBool}, "interactive": {kindBool},
		"t": {kindBool}, "tty": {kindBool},
		"e": {kindSlice}, "env": {kindSlice}, "env-file": {kindSlice},
		"p": {kindSlice}, "publish": {kindSlice},
		"P": {kindBool}, "publish-all": {kindBool},
		"v": {kindSlice}, "volume": {kindSlice}, "mount": {kindSlice},
		"w": {kindValue}, "workdir": {kindValue},
		"u": {kindValue}, "user": {kindValue},
		"m": {kindValue}, "memory": {kindValue},
		"cpus": {kindValue}, "cpu-quota": {kindValue}, "cpu-period": {kindValue},
		"disk": {kindValue}, "storage-opt": {kindValue},
		"pids-limit": {kindValue},
		"ulimit":     {kindSlice},
		"label":      {kindSlice}, "l": {kindSlice},
		"restart": {kindValue},
		"rm":      {kindBool},
		"network": {kindValue}, "net": {kindValue},
		"entrypoint":  {kindValue},
		"stop-signal": {kindValue}, "stop-timeout": {kindValue},
		"add-host":   {kindSlice},
		"pull":       {kindValue},
		"privileged": {kindBool},
		"cap-add":    {kindSlice}, "cap-drop": {kindSlice},
		"dns": {kindSlice}, "memory-swap": {kindValue}, "shm-size": {kindValue},
		"sysctl": {kindSlice}, "tmpfs": {kindSlice}, "read-only": {kindBool},
		"device": {kindSlice}, "init": {kindBool}, "pid": {kindValue}, "ipc": {kindValue},
		"platform": {kindValue}, "userns": {kindValue}, "group-add": {kindSlice},
		"log-opt":    {kindSlice},
		"health-cmd": {kindValue}, "health-interval": {kindValue},
		"health-timeout": {kindValue}, "health-start-period": {kindValue},
		"health-retries":     {kindValue},
		"memory-reservation": {kindValue}, "memory-swappiness": {kindValue},
		"oom-kill-disable": {kindBool}, "oom-score-adj": {kindValue},
		"kernel-memory": {kindValue}, "cpu-shares": {kindValue},
		"label-file": {kindSlice}, "security-opt": {kindSlice},
		"isolation": {kindValue}, "volume-driver": {kindValue},
		"link": {kindSlice}, "expose": {kindSlice}, "detach-keys": {kindValue},
		"sig-proxy": {kindBool}, "cidfile": {kindValue},
	}
}

// CmdRun implements `socker run`.
func CmdRun(argv []string) error {
	a, err := parse(argv, specRun(), "run")
	if err != nil {
		return err
	}
	rest := a.rest
	if len(rest) == 0 {
		return fmt.Errorf("socker: 'socker run' requires the name of a Socker Hub image\nSee 'socker run --help'")
	}
	o := runOptionsFromArgs(a)
	o.imageRef = rest[0]
	o.cmd = rest[1:]

	img, err := resolveImage(o.imageRef, false)
	if err != nil {
		return err
	}

	cid := store.NewID()
	if a.Str("cidfile", "") != "" {
		os.WriteFile(a.Str("cidfile", ""), []byte(cid), 0644)
	}

	c, warns, err := containerFromImage(img, o, cid)
	if err != nil {
		return err
	}
	if o.name == "" {
		c.Name = store.NewName()
	}
	for _, w := range warns {
		fmt.Fprintln(os.Stderr, w)
	}
	if o.detach {
		c.State.Status = "created"
	}
	if err := prepareContainer(c, o.interactive); err != nil {
		return err
	}
	store.EmitEvent("create", c.ID, c.Image)

	if o.detach {
		return startDetached(c)
	}
	return runForeground(c, o)
}

// CmdCreate implements `socker create`.
func CmdCreate(argv []string) error {
	a, err := parse(argv, specRun(), "create")
	if err != nil {
		return err
	}
	rest := a.rest
	if len(rest) == 0 {
		return fmt.Errorf("socker: 'socker create' requires an image")
	}
	o := runOptionsFromArgs(a)
	o.imageRef = rest[0]
	o.cmd = rest[1:]
	o.detach = true
	img, err := resolveImage(o.imageRef, false)
	if err != nil {
		return err
	}
	cid := store.NewID()
	c, warns, err := containerFromImage(img, o, cid)
	if err != nil {
		return err
	}
	if o.name == "" {
		c.Name = store.NewName()
	}
	c.State.Status = "created"
	for _, w := range warns {
		fmt.Fprintln(os.Stderr, w)
	}
	if err := prepareContainer(c, false); err != nil {
		return err
	}
	store.EmitEvent("create", c.ID, c.Image)
	if a.Bool("q") || a.Bool("quiet") {
		fmt.Println(c.ID)
	} else {
		fmt.Println(c.ID)
	}
	return nil
}

func runOptionsFromArgs(a *args) runOptions {
	network := a.Str("network", a.Str("net", "userspace"))
	return runOptions{
		name:        a.Str("name", ""),
		hostname:    a.Str("hostname", a.Str("h", "")),
		env:         append(a.List("e"), a.List("env")...),
		envFiles:    a.List("env-file"),
		binds:       append(a.List("v"), a.List("volume")...),
		ports:       append(a.List("p"), a.List("publish")...),
		entrypoint:  a.Str("entrypoint", ""),
		workdir:     a.Str("workdir", a.Str("w", "")),
		user:        a.Str("user", a.Str("u", "")),
		memory:      a.Str("memory", a.Str("m", "")),
		cpus:        a.Str("cpus", ""),
		cpuQuota:    a.Str("cpu-quota", ""),
		cpuPeriod:   a.Str("cpu-period", ""),
		disk:        a.Str("disk", ""),
		storageOpt:  a.Str("storage-opt", ""),
		pids:        a.Str("pids-limit", ""),
		ulimits:     a.List("ulimit"),
		labels:      append(a.List("label"), a.List("l")...),
		restart:     a.Str("restart", ""),
		network:     network,
		killSig:     a.Str("stop-signal", ""),
		stopTimeout: intOrNil(a.Str("stop-timeout", "")),
		extraHosts:  a.List("add-host"),
		detach:      a.Bool("d"),
		interactive: a.Bool("i"),
		tty:         a.Bool("t"),
		rm:          a.Bool("rm"),
		privileged:  a.Bool("privileged"),
		publishAll:  a.Bool("P") || a.Bool("publish-all"),
		logTS:       false,
		health:      a.Str("health-cmd", ""),
		healthInt:   a.Str("health-interval", ""),
		healthTO:    a.Str("health-timeout", ""),
		healthStart: a.Str("health-start-period", ""),
		healthRetry: a.Str("health-retries", ""),
	}
}

func intOrNil(s string) int {
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// prepareContainer materializes the rootfs, etc files, shim and config.
func prepareContainer(c *store.Container, interactive bool) error {
	// record the resolved entrypoint+cmd for ps/inspect
	argv := finalArgvLocal(c)
	c.Path = argv[0]
	c.Args = argv[1:]
	dir := store.ContainerDir(c.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := copyRootfs(c.ImageDir, c.ID); err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("socker: cannot create container rootfs: %v", err)
	}
	// docker-parity /etc files inside the container rootfs
	if err := engine.WriteEtcFiles(c); err != nil {
		os.RemoveAll(dir)
		return err
	}
	if err := engine.InstallShim(c); err != nil {
		os.RemoveAll(dir)
		return err
	}
	if interactive {
		syscall.Mkfifo(filepath.Join(dir, "stdin.fifo"), 0600)
	}
	if err := store.SaveContainer(c); err != nil {
		os.RemoveAll(dir)
		return err
	}
	return nil
}

// startDetached daemonizes `socker supervisor <id>` and returns.
func startDetached(c *store.Container) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "supervisor", c.ID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("socker: cannot start supervisor: %v", err)
	}
	go cmd.Wait()
	fmt.Println(c.ID)
	return nil
}

// runForeground runs the container attached to the current terminal.
func runForeground(c *store.Container, o runOptions) error {
	argv := finalArgvLocal(c)
	chain, err := engine.ChainArgv(c, argv)
	if err != nil {
		return err
	}

	// validate published ports early (docker-like error before starting)
	for _, b := range c.NetworkSettings.Ports {
		if err := probePort(b); err != nil {
			return fmt.Errorf("socker: cannot publish container port %d -> host %s:%d: %v", b.ContPort, b.HostIP, b.HostPort, err)
		}
	}
	relayPath, relayCloser := startRelayForeground(c)
	defer relayCloser()

	logFile, err := os.OpenFile(store.ContLog(c.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	var stdout io.Writer = os.Stdout
	if !o.tty {
		stdout = io.MultiWriter(os.Stdout, logFile)
	} else {
		stdout = io.MultiWriter(os.Stdout, logFile)
	}

	cmd := exec.Command(chain[0], chain[1:]...)
	cmd.Env = engine.ContainerEnv(c)
	if o.interactive {
		// fifo keeps stdin open without a writer until attach closes
		fifo := filepath.Join(store.ContainerDir(c.ID), "stdin.fifo")
		if _, err := os.Stat(fifo); err == nil {
			fd, err := os.OpenFile(fifo, os.O_RDWR, 0)
			if err == nil {
				defer fd.Close()
				// write terminal input into fifo from a goroutine
				go func() {
					io.Copy(fd, os.Stdin)
				}()
			}
		}
	}
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, logFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	var restore func()
	if o.tty && engine.IsTerminal(os.Stdin.Fd()) {
		if r, err := engine.MakeRaw(os.Stdin.Fd()); err == nil {
			restore = r
		}
	}

	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	if err := cmd.Start(); err != nil {
		if restore != nil {
			restore()
		}
		return fmt.Errorf("socker: cannot start container: %v", err)
	}

	sid := cmd.Process.Pid
	pgid := sid
	if strings.Contains(chain[0], "memlimit") {
		if child := engine.FirstChild(sid, 8*time.Second); child > 0 {
			pgid = engine.PgidOf(child)
			if pgid <= 0 {
				pgid = child
			}
		}
	}

	c.State.Sid, c.State.Pgid, c.State.Pid = sid, pgid, sid
	c.State.Running = true
	c.State.Status = "running"
	c.State.StartedAt = store.NowRFC3339()
	store.SaveContainer(c)
	store.EmitEvent("start", c.ID, c.Image)

	// relay PID recorded for inspect
	if relayPath != "" {
		c, _ = store.LoadContainer(c.ID)
		c.NetworkSettings.Ports = c.NetworkSettings.Ports // unchanged
		store.SaveContainer(c)
	}

	// forward terminal signals to the container session
	forwarded := false
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	stopResize := make(chan struct{})
	go engine.PipeResize(os.Stdin.Fd(), sid, winch, stopResize)

	var code int
loop:
	for {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGINT && o.interactive && !o.tty {
				// docker: Ctrl-C in -i non-tty: SIGINT to process
			}
			forwarded = true
			engine.KillSession(sid, sig.(syscall.Signal))
		case err := <-exited:
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code = ee.ExitCode()
					if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
						code = 128 + int(ws.Signal())
					}
				} else {
					code = 126
				}
			}
			break loop
		}
	}
	close(stopResize)
	if restore != nil {
		restore()
	}
	signal.Stop(sigCh)

	// final state
	c, _ = store.LoadContainer(c.ID)
	c.State.Running = false
	c.State.Status = "exited"
	c.State.Sid, c.State.Pgid, c.State.Pid = 0, 0, 0
	c.State.ExitCode = code
	c.State.FinishedAt = store.NowRFC3339()
	store.SaveContainer(c)
	store.EmitEvent("die", c.ID, c.Image)
	engine.KillSession(sid, syscall.SIGKILL)
	_ = forwarded

	if o.rm {
		os.RemoveAll(store.ContainerDir(c.ID))
		store.EmitEvent("destroy", c.ID, c.Image)
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

func finalArgvLocal(c *store.Container) []string {
	var ep, cmd []string
	if len(c.HostConfig.Entrypoint) > 0 {
		ep = c.HostConfig.Entrypoint
	}
	if len(c.Cmd) > 0 {
		cmd = c.Cmd
	}
	out := append([]string{}, ep...)
	out = append(out, cmd...)
	if len(out) == 0 {
		out = []string{"/bin/sh"}
	}
	c.Path = out[0]
	c.Args = out[1:]
	return out
}

func probePort(b store.PortBinding) error {
	if b.HostPort == 0 {
		return nil
	}
	l, err := net_listenAny(fmt.Sprintf("%s:%d", b.HostIP, b.HostPort), b.Proto)
	if err != nil {
		return err
	}
	l.Close()
	return nil
}

// startRelayForeground spawns the relay child (shared with supervisor).
func startRelayForeground(c *store.Container) (string, func()) {
	return engine.StartRelayPublic(c)
}

/* ------------------------- start / lifecycle ------------------------- */

// CmdStart implements `socker start`.
func CmdStart(argv []string) error {
	a, err := parse(argv, spec{"i": {kindBool}, "interactive": {kindBool}, "a": {kindBool}, "attach": {kindBool}, "detach-keys": {kindValue}}, "start")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker start' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		if c.State.Status == "running" || c.State.Status == "paused" {
			fmt.Println(c.ID)
			continue
		}
		if _, err := os.Stat(store.ContRootfs(c.ID)); err != nil {
			return fmt.Errorf("socker: container %s rootfs is missing; recreate the container", ref)
		}
		// reset state for a fresh run
		c.State.Status = "created"
		c.State.Running = false
		c.State.Paused = false
		c.State.ExitCode = 0
		c.State.OOMKilled = false
		c.State.DiskKilled = false
		c.State.Error = ""
		c.State.StartedAt = ""
		c.State.FinishedAt = ""
		store.SaveContainer(c)
		if a.Bool("a") || a.Bool("attach") {
			// attach mode: run in foreground (best-effort)
			fmt.Fprintf(os.Stderr, "socker: attach start is not supported for rootless supervisor chains; starting detached\n")
		}
		if err := startDetached(c); err != nil {
			return err
		}
	}
	return nil
}

// CmdStop implements `socker stop`.
func CmdStop(argv []string) error {
	a, err := parse(argv, spec{"s": {kindValue}, "signal": {kindValue}, "t": {kindValue}, "time": {kindValue}}, "stop")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker stop' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		if err := stopContainer(c, a.Str("signal", a.Str("s", c.HostConfig.StopSignal)), timeoutOf(a, c)); err != nil {
			return err
		}
		fmt.Println(c.ID)
	}
	return nil
}

func timeoutOf(a *args, c *store.Container) int {
	t := a.Str("t", a.Str("time", ""))
	if t != "" {
		if n, err := strconv.Atoi(t); err == nil {
			return n
		}
	}
	if c.HostConfig.StopTimeout > 0 {
		return c.HostConfig.StopTimeout
	}
	return 10
}

func stopContainer(c *store.Container, sigName string, timeout int) error {
	if !store.Alive(c) {
		return nil
	}
	sig := signalFromName(sigName, syscall.SIGTERM)
	// mark stop request so supervisor does not restart
	os.WriteFile(filepath.Join(store.ContainerDir(c.ID), ".stop-requested"), []byte("1"), 0644)
	store.EmitEvent("stop", c.ID, c.Image)
	sid := c.State.Sid
	if sid <= 0 {
		sid = c.State.Pid
	}
	engine.KillSession(sid, sig)
	// wait for exit (state file updated by supervisor)
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		cur, err := store.LoadContainer(c.ID)
		if err != nil {
			return nil
		}
		if cur.State.Status == "exited" || cur.State.Status == "created" {
			return nil
		}
		if !store.Alive(cur) {
			return nil
		}
	}
	// escalate
	engine.KillSession(sid, syscall.SIGKILL)
	engine.WaitGone(sid, 5*time.Second)
	return nil
}

func signalFromName(name string, def syscall.Signal) syscall.Signal {
	if name == "" {
		return def
	}
	s := strings.TrimPrefix(strings.TrimPrefix(strings.ToUpper(name), "SIG"), "")
	switch s {
	case "HUP":
		return syscall.SIGHUP
	case "INT":
		return syscall.SIGINT
	case "QUIT":
		return syscall.SIGQUIT
	case "USR1":
		return syscall.SIGUSR1
	case "USR2":
		return syscall.SIGUSR2
	case "TERM":
		return syscall.SIGTERM
	case "KILL":
		return syscall.SIGKILL
	case "STOP":
		return syscall.SIGSTOP
	case "CONT":
		return syscall.SIGCONT
	}
	return def
}

// CmdKill implements `socker kill`.
func CmdKill(argv []string) error {
	a, err := parse(argv, spec{"s": {kindValue}, "signal": {kindValue}}, "kill")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker kill' requires at least 1 argument")
	}
	sig := signalFromName(a.Str("signal", a.Str("s", "SIGKILL")), syscall.SIGKILL)
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		if !store.Alive(c) {
			return fmt.Errorf("socker: cannot kill container: %s: not running", ref)
		}
		sid := c.State.Sid
		if sid <= 0 {
			sid = c.State.Pid
		}
		engine.KillSession(sid, sig)
		fmt.Println(c.ID)
	}
	return nil
}

// CmdRestart implements `socker restart`.
func CmdRestart(argv []string) error {
	a, err := parse(argv, spec{"t": {kindValue}, "time": {kindValue}}, "restart")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker restart' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		if store.Alive(c) {
			if err := stopContainer(c, c.HostConfig.StopSignal, timeoutOf(a, c)); err != nil {
				return err
			}
		}
		c.State.Status = "created"
		c.State.StartedAt = ""
		c.State.ExitCode = 0
		store.SaveContainer(c)
		if err := startDetached(c); err != nil {
			return err
		}
		fmt.Println(c.ID)
	}
	return nil
}

// CmdPause / CmdUnpause.
func CmdPause(argv []string) error {
	return pauseCommon(argv, true)
}
func CmdUnpause(argv []string) error {
	return pauseCommon(argv, false)
}

func pauseCommon(argv []string, pause bool) error {
	if len(argv) == 0 {
		cmd := "pause"
		if !pause {
			cmd = "unpause"
		}
		return fmt.Errorf("socker: 'socker %s' requires at least 1 argument", cmd)
	}
	for _, ref := range argv {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		if pause {
			if c.State.Status != "running" {
				return fmt.Errorf("socker: cannot pause container %s: not running", ref)
			}
			engine.KillGroup(c.State.Pgid, syscall.SIGSTOP)
			c.State.Paused = true
			c.State.Status = "paused"
			store.SaveContainer(c)
			store.EmitEvent("pause", c.ID, c.Image)
		} else {
			if c.State.Status != "paused" {
				return fmt.Errorf("socker: container %s is not paused", ref)
			}
			engine.KillGroup(c.State.Pgid, syscall.SIGCONT)
			c.State.Paused = false
			c.State.Status = "running"
			store.SaveContainer(c)
			store.EmitEvent("unpause", c.ID, c.Image)
		}
		fmt.Println(c.ID)
	}
	return nil
}

// CmdRm implements `socker rm`.
func CmdRm(argv []string) error {
	a, err := parse(argv, spec{"f": {kindBool}, "force": {kindBool}, "v": {kindBool}, "volumes": {kindBool}, "link": {kindBool}}, "rm")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker rm' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			if a.Bool("f") {
				continue
			}
			return err
		}
		if store.Alive(c) {
			if !a.Bool("f") {
				return fmt.Errorf("socker: cannot remove container %q: container is running; stop it first or use -f", ref)
			}
			os.WriteFile(filepath.Join(store.ContainerDir(c.ID), ".stop-requested"), []byte("1"), 0644)
			stopContainer(c, "SIGKILL", 2)
		}
		// kill relay if any
		if p, err := os.ReadFile(filepath.Join(store.ContainerDir(c.ID), "relay.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(p))); err == nil && pid > 0 {
				syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		os.RemoveAll(store.ContainerDir(c.ID))
		store.EmitEvent("destroy", c.ID, c.Image)
		fmt.Println(c.ID)
	}
	return nil
}

// CmdRename implements `socker rename`.
func CmdRename(argv []string) error {
	if len(argv) != 2 {
		return fmt.Errorf("socker: 'socker rename' requires 2 arguments: CONTAINER NEW_NAME")
	}
	c, err := store.LoadContainer(argv[0])
	if err != nil {
		return err
	}
	c.Name = argv[1]
	if err := store.SaveContainer(c); err != nil {
		return err
	}
	store.EmitEvent("rename", c.ID, c.Image)
	return nil
}

// CmdUpdate implements `socker update` (limits are applied on next start).
func CmdUpdate(argv []string) error {
	a, err := parse(argv, spec{
		"m": {kindValue}, "memory": {kindValue},
		"cpus":      {kindValue},
		"cpu-quota": {kindValue}, "cpu-period": {kindValue},
		"disk": {kindValue}, "storage-opt": {kindValue},
		"pids-limit": {kindValue},
		"ulimit":     {kindSlice},
		"restart":    {kindValue},
	}, "update")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker update' requires at least 1 argument")
	}
	for _, ref := range a.rest {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		hc := &c.HostConfig
		changed := false
		if v := a.Str("memory", a.Str("m", "")); v != "" {
			b, err := unitsRAMInBytes(v)
			if err != nil {
				return err
			}
			hc.Memory = b
			changed = true
		}
		if v := a.Str("cpus", ""); v != "" {
			f, err := atof(v)
			if err != nil {
				return err
			}
			hc.NanoCPUs = int64(f * 1e9)
			changed = true
		}
		if v := a.Str("cpu-quota", ""); v != "" {
			q, _ := strconv.Atoi(strings.TrimSuffix(v, "us"))
			hc.CpuQuota = int64(q)
			if hc.CpuPeriod == 0 {
				hc.CpuPeriod = 100000
			}
			changed = true
		}
		if v := a.Str("disk", a.Str("storage-opt", "")); v != "" {
			if strings.Contains(v, "=") {
				kv := strings.SplitN(v, "=", 2)
				if kv[0] == "size" {
					b, err := unitsRAMInBytes(kv[1])
					if err != nil {
						return err
					}
					hc.DiskBytes = b
				}
			} else {
				b, err := unitsRAMInBytes(v)
				if err != nil {
					return err
				}
				hc.DiskBytes = b
			}
			changed = true
		}
		if v := a.Str("pids-limit", ""); v != "" {
			p, _ := strconv.Atoi(v)
			hc.PidsLimit = int64(p)
			changed = true
		}
		if v := a.Str("restart", ""); v != "" {
			c.Restart.Policy = v
			changed = true
		}
		if len(a.List("ulimit")) > 0 {
			if hc.Ulimits == nil {
				hc.Ulimits = map[string]int64{}
			}
			for _, u := range a.List("ulimit") {
				kv := strings.SplitN(u, "=", 2)
				if len(kv) == 2 {
					b, err := unitsRAMInBytes(kv[1])
					if err == nil {
						hc.Ulimits[kv[0]] = b
					}
				}
			}
			changed = true
		}
		store.SaveContainer(c)
		if changed {
			fmt.Fprintf(os.Stderr, "socker: limits updated for %s — restart the container ('socker restart %s') for CPU/memory enforcement to re-arm\n", c.ID, c.ID)
		}
		fmt.Println(c.ID)
	}
	return nil
}

// CmdWait implements `socker wait`.
func CmdWait(argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("socker: 'socker wait' requires at least 1 argument")
	}
	for _, ref := range argv {
		c, err := store.LoadContainer(ref)
		if err != nil {
			return err
		}
		for {
			cur, err := store.LoadContainer(c.ID)
			if err != nil {
				return err
			}
			if cur.State.Status == "exited" || !store.Alive(cur) {
				fmt.Println(cur.State.ExitCode)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return nil
}

/* ------------------------- exec / attach ------------------------- */

// CmdExec implements `socker exec`.
func CmdExec(argv []string) error {
	a, err := parse(argv, spec{
		"d": {kindBool}, "detach": {kindBool},
		"i": {kindBool}, "interactive": {kindBool},
		"t": {kindBool}, "tty": {kindBool},
		"e": {kindSlice}, "env": {kindSlice}, "env-file": {kindSlice},
		"w": {kindValue}, "workdir": {kindValue},
		"u": {kindValue}, "user": {kindValue},
		"privileged": {kindBool},
	}, "exec")
	if err != nil {
		return err
	}
	if len(a.rest) < 2 {
		return fmt.Errorf("socker: 'socker exec' requires at least 2 arguments")
	}
	c, err := store.LoadContainer(a.rest[0])
	if err != nil {
		return err
	}
	if !store.Alive(c) {
		return fmt.Errorf("socker: container %s is not running", a.rest[0])
	}
	cmdArgv := a.rest[1:]

	// exec gets a fresh container snapshot with overrides
	ec := *c
	if u := a.Str("user", a.Str("u", "")); u != "" {
		ec.User = u
	}
	if w := a.Str("workdir", a.Str("w", "")); w != "" {
		ec.WorkingDir = w
	}
	ec.Env = append(append([]string{}, c.Env...), parseEnvLines(append(a.List("e"), a.List("env")...))...)
	ec.Env = append(ec.Env, parseEnvLines(a.List("env-file"))...)
	ec.HostConfig.Binds = c.HostConfig.Binds

	chain, err := engine.ChainArgv(&ec, cmdArgv)
	if err != nil {
		return err
	}
	if a.Bool("d") {
		cmd := exec.Command(chain[0], chain[1:]...)
		cmd.Env = engine.ContainerEnv(&ec)
		cmd.Stdout, cmd.Stderr, cmd.Stdin = nil, nil, nil
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		go cmd.Wait()
		return nil
	}
	cmd := exec.Command(chain[0], chain[1:]...)
	cmd.Env = engine.ContainerEnv(&ec)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var restore func()
	if a.Bool("t") && engine.IsTerminal(os.Stdin.Fd()) {
		if r, err := engine.MakeRaw(os.Stdin.Fd()); err == nil {
			restore = r
		}
	}
	if err := cmd.Run(); err != nil {
		if restore != nil {
			restore()
		}
		if ee, ok := err.(*exec.ExitError); ok {
			code := ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
			os.Exit(code)
		}
		return err
	}
	if restore != nil {
		restore()
	}
	return nil
}

// CmdAttach implements `socker attach` (output follow; stdin via fifo when -i).
func CmdAttach(argv []string) error {
	a, err := parse(argv, spec{
		"i": {kindBool}, "stdin": {kindBool},
		"o": {kindValue}, "stdout": {kindBool},
		"stderr": {kindBool}, "detach-keys": {kindValue},
		"no-stdin": {kindBool}, "sig-proxy": {kindBool},
	}, "attach")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker attach' requires an argument")
	}
	c, err := store.LoadContainer(a.rest[0])
	if err != nil {
		return err
	}
	if !store.Alive(c) {
		return fmt.Errorf("socker: cannot attach to container %s: not running", a.rest[0])
	}
	wantStdin := a.Bool("i") && !a.Bool("no-stdin")
	if wantStdin {
		fifo := filepath.Join(store.ContainerDir(c.ID), "stdin.fifo")
		if _, err := os.Stat(fifo); err == nil {
			fd, err := os.OpenFile(fifo, os.O_WRONLY, 0)
			if err == nil {
				go io.Copy(fd, os.Stdin)
			}
		} else {
			fmt.Fprintln(os.Stderr, "socker: container was not started with -i; attaching output only")
		}
	}
	return followLogs(c.ID, 0, false, false)
}

var _ = registry.NormalizeRef // keep import
