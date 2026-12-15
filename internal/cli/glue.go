package cli

// glue.go — small shared utilities.

import (
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"socker/internal/engine"
	"socker/internal/registry"
	"socker/internal/store"
	"socker/internal/units"
)

func unitsRAMInBytes(s string) (int64, error) { return units.RAMInBytes(s) }
func unitsHumanSize(b int64) string           { return units.HumanSize(b) }
func unitsSeconds(s string) (int, error)      { return units.Seconds(s) }

// atof parses a float like "0.5".
func atof(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}

// shellWords splits a shell-form string (quotes respected, no expansion).
func shellWords(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle, inDouble := false, false
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\' && !inSingle:
			esc = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		case (r == ' ' || r == '\t') && !inSingle && !inDouble:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func parseTime(ts string) (time.Time, error) {
	return time.Parse("2006-01-02T15:04:05.999999999Z07:00", ts)
}

// humanCreated renders docker "Created" column style relative time.
func humanCreated(ts string) string {
	t, err := parseTime(ts)
	if err != nil {
		return ts
	}
	return humanDuration(time.Since(t)) + " ago"
}

// humanDuration renders "5 seconds", "2 hours", "3 days".
func humanDuration(d time.Duration) string {
	secs := int(d.Seconds())
	switch {
	case secs < 0:
		return "0 seconds"
	case secs < 60:
		return fmt.Sprintf("%d second%s", secs, plural(secs))
	case secs < 3600:
		m := secs / 60
		return fmt.Sprintf("%d minute%s", m, plural(m))
	case secs < 86400:
		h := secs / 3600
		return fmt.Sprintf("%d hour%s", h, plural(h))
	default:
		days := secs / 86400
		return fmt.Sprintf("%d day%s", days, plural(days))
	}
}

// humanStatus renders the docker STATUS column.
func humanStatus(c *store.Container) string {
	switch c.State.Status {
	case "running":
		up := ""
		if t, err := parseTime(c.State.StartedAt); err == nil {
			up = humanDuration(time.Since(t))
		}
		if c.State.Health.Status == "healthy" || c.State.Health.Status == "unhealthy" {
			return "Up " + up + " (" + c.State.Health.Status + ")"
		}
		return "Up " + up
	case "paused":
		return "Up (Paused)"
	case "restarting":
		return "Restarting"
	case "exited":
		return fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, humanDuration(time.Since(mustParseOrNow(c.State.FinishedAt))))
	case "created":
		return "Created"
	default:
		return c.State.Status
	}
}

func mustParseOrNow(ts string) time.Time {
	t, err := parseTime(ts)
	if err != nil {
		return time.Now()
	}
	return t
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// engineResolvedPorts bridges store types to the engine.
func engineResolvedPorts(b []store.PortBinding) []store.PortBinding {
	return engine.ResolvedPorts(b)
}

// net_listenAny probes a host port for availability (tcp/udp).
func net_listenAny(addr string, proto string) (io.Closer, error) {
	if proto == "udp" {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, err
		}
		return pc, nil
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return l, nil
}

// execOutput runs a command and captures stdout.
func execOutput(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.Output()
	return string(out), err
}

// totalMem reads MemTotal from /proc/meminfo.
func totalMem() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			kb, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "MemTotal:"), "kB")), 10, 64)
			return kb * 1024
		}
	}
	return 0
}

func numCPU() int { return runtime.NumCPU() }

func uname() string {
	var u syscall.Utsname
	if err := syscall.Uname(&u); err != nil {
		return "linux"
	}
	b := make([]byte, 0, 65)
	for _, r := range u.Release {
		if r == 0 {
			break
		}
		b = append(b, byte(r))
	}
	d := make([]byte, 0, 65)
	for _, r := range u.Nodename {
		if r == 0 {
			break
		}
		d = append(d, byte(r))
	}
	return string(d) + " " + string(b)
}

func goArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return runtime.GOARCH
}

func prootShort() string {
	proot, err := store.Binary("proot")
	if err != nil {
		return "missing"
	}
	out, _ := execOutput(proot, "--version")
	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "v5.") || strings.HasPrefix(f, "v4.") {
			return f
		}
	}
	return "unknown"
}

// filepathWalk is a tiny wrapper to avoid importing path/filepath everywhere.
func filepath_Walk(root string, fn func(string, os.FileInfo, error) error) error {
	return filepath.Walk(root, fn)
}

// filepathWalk walks a tree.
func filepathWalk(root string, fn func(string, os.FileInfo, error) error) error {
	return filepath.Walk(root, fn)
}

// registryNew constructs a hub client (bridge for query.go).
func registryNew(cfg *store.Config) *registryClient {
	return registryNewImpl(cfg)
}

type registryClient = registry.Client

func registryNewImpl(cfg *store.Config) *registry.Client {
	return registry.New(cfg)
}

// termiosSave/termiosSet support password reading.
func termiosSave(fd int) (*syscall.Termios, func()) {
	var st syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd), 0x5401,
		uintptr(unsafe.Pointer(&st)), 0, 0, 0)
	if errno != 0 {
		return nil, nil
	}
	old := st
	return &st, func() { termiosSet(fd, &old) }
}

func termiosSet(fd int, st *syscall.Termios) {
	syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd), 0x5402,
		uintptr(unsafe.Pointer(st)), 0, 0, 0)
}

// normalizeGzip gzips a plain tar file in place if it is not already gzip.
func normalizeGzip(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	head := make([]byte, 2)
	io.ReadFull(f, head)
	f.Close()
	if head[0] == 0x1f && head[1] == 0x8b {
		return // already gzip
	}
	src, err := os.Open(path)
	if err != nil {
		return
	}
	tmp := path + ".gz"
	dst, err := os.Create(tmp)
	if err != nil {
		src.Close()
		return
	}
	gz := gzip.NewWriter(dst)
	io.Copy(gz, src)
	gz.Close()
	dst.Close()
	src.Close()
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// probeProot runs proot against an empty rootfs and reports whether ptrace
// interception worked (execve-not-found means proot reached the tracee).
func probeProot(proot, testRoot string) (string, string, bool) {
	cmd := exec.Command(proot, "-r", testRoot, "-b", "/proc", "/bin/true")
	out, err := cmd.CombinedOutput()
	o := string(out)
	if err == nil {
		return o, "", true
	}
	if strings.Contains(o, "not found (root =") {
		return o, "", true // proot intercepted execve: ptrace works
	}
	return o, err.Error(), false
}

func errMsgSuffix(m string) string {
	if m == "" {
		return ""
	}
	return "(" + strings.SplitN(m, "\n", 2)[0] + ")"
}

// execLookPath resolves a command name through PATH.
func execLookPath(name string) (string, error) {
	return exec.LookPath(name)
}
