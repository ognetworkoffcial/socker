package cli

// query.go — read-only commands: ps, images, inspect, logs, top, stats,
// port, events, history, diff, df, version, info, doctor.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"socker/internal/engine"
	"socker/internal/registry"
	"socker/internal/store"
	"socker/internal/units"
)

/* ------------------------------- ps ------------------------------- */

func CmdPs(argv []string) error {
	a, err := parse(argv, spec{
		"a": {kindBool}, "all": {kindBool},
		"q": {kindBool}, "quiet": {kindBool},
		"l": {kindBool}, "latest": {kindBool},
		"s": {kindBool}, "size": {kindBool},
		"n": {kindValue}, "last": {kindValue},
		"filter": {kindSlice}, "f": {kindSlice},
		"format": {kindValue}, "no-trunc": {kindBool},
	}, "ps")
	if err != nil {
		return err
	}
	containers := store.ListContainers()
	// newest first (docker default)
	sort.Slice(containers, func(i, j int) bool {
		return containers[i].Created > containers[j].Created
	})
	filters := append(a.List("filter"), a.List("f")...)
	onlyRunning := !a.Bool("a") && !a.Bool("all") && a.Str("n", a.Str("last", "")) == "" && !a.Bool("l")

	var out []*store.Container
	for _, c := range containers {
		c, _ = store.RefreshState(c)
		if onlyRunning && (c.State.Status == "exited" || c.State.Status == "created") {
			continue
		}
		if !matchFilters(c, filters) {
			continue
		}
		out = append(out, c)
	}
	if v := a.Str("n", a.Str("last", "")); v != "" {
		n, _ := strconv.Atoi(v)
		if n < len(out) {
			out = out[:n]
		}
	}
	if a.Bool("l") && len(out) > 1 {
		out = out[:1]
	}

	if a.Bool("q") {
		for _, c := range out {
			fmt.Println(c.ID)
		}
		return nil
	}
	if f := a.Str("format", ""); f != "" {
		return formatContainers(f, out)
	}

	w := []int{12, 6, 30, 12, 16, 20, 12}
	fmt.Printf("%-*s  %-*s  %-*s  %-*s  %-*s  %-*s  %-*s\n",
		w[0], "CONTAINER ID", w[1], "IMAGE", w[2], "COMMAND", w[3], "CREATED",
		w[4], "STATUS", w[5], "PORTS", w[6], "NAMES")
	for _, c := range out {
		cmd := strings.Join(append([]string{c.Path}, c.Args...), " ")
		cmd = strings.TrimPrefix(cmd, "/")
		if !a.Bool("no-trunc") {
			cmd = truncate(cmd, 28)
		}
		ports := portsString(c)
		fmt.Printf("%-*s  %-*s  %-*s  %-*s  %-*s  %-*s  %-*s\n",
			w[0], c.ID, w[1], c.Image, w[2], cmd, w[3], humanCreated(c.Created),
			w[4], humanStatus(c), w[5], truncate(ports, 18), w[6], c.Name)
	}
	return nil
}

func matchFilters(c *store.Container, filters []string) bool {
	for _, f := range filters {
		kv := strings.SplitN(f, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "status":
			if !strings.EqualFold(c.State.Status, kv[1]) {
				return false
			}
		case "name":
			if !strings.Contains(c.Name, kv[1]) && !strings.Contains(c.ID, kv[1]) {
				return false
			}
		case "id":
			if !strings.HasPrefix(c.ID, kv[1]) {
				return false
			}
		case "ancestor":
			if c.Image != kv[1] {
				return false
			}
		case "label":
			lk := kv[1]
			lv := ""
			if i := strings.Index(lk, "="); i >= 0 {
				lk, lv = lk[:i], lk[i+1:]
			}
			if v, ok := c.Labels[lk]; !ok || (lv != "" && v != lv) {
				return false
			}
		}
	}
	return true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}

func portsString(c *store.Container) string {
	var parts []string
	seen := map[string]bool{}
	for _, b := range c.NetworkSettings.Ports {
		key := fmt.Sprintf("%d/%s", b.ContPort, b.Proto)
		if seen[key] {
			continue
		}
		seen[key] = true
		parts = append(parts, fmt.Sprintf("%s:%d->%d/%s", b.HostIP, b.HostPort, b.ContPort, b.Proto))
	}
	return strings.Join(parts, ", ")
}

func formatContainers(f string, list []*store.Container) error {
	if strings.Contains(f, "{{json .}}") || f == "json" {
		for _, c := range list {
			b, _ := json.Marshal(c)
			fmt.Println(string(b))
		}
		return nil
	}
	t, err := template.New("ps").Parse(f)
	if err != nil {
		return err
	}
	for _, c := range list {
		data := map[string]any{
			"ID":        c.ID,
			"Image":     c.Image,
			"Names":     c.Name,
			"Name":      c.Name,
			"State":     c.State.Status,
			"Status":    humanStatus(c),
			"Ports":     portsString(c),
			"Command":   strings.Join(append([]string{c.Path}, c.Args...), " "),
			"CreatedAt": c.Created,
		}
		if err := t.Execute(os.Stdout, data); err != nil {
			return err
		}
		fmt.Println()
	}
	return nil
}

/* ------------------------------ images ----------------------------- */

func CmdImages(argv []string) error {
	a, err := parse(argv, spec{
		"a": {kindBool}, "all": {kindBool},
		"q": {kindBool}, "quiet": {kindBool},
		"digests": {kindBool},
		"filter":  {kindSlice}, "f": {kindSlice},
		"format": {kindValue}, "no-trunc": {kindBool},
		"reference": {kindSlice},
		"tree":      {kindBool},
	}, "images")
	if err != nil {
		return err
	}
	imgs := store.ListImages()
	if a.Bool("q") {
		for _, im := range imgs {
			fmt.Println(im.ID)
		}
		return nil
	}
	if f := a.Str("format", ""); f != "" && f != "table" {
		t, err := template.New("images").Parse(f)
		if err != nil {
			return err
		}
		for _, im := range imgs {
			data := map[string]any{
				"Repository": strings.SplitN(im.Name, ":", 2)[0],
				"Tag":        tagOf(im.Name),
				"ID":         im.ID,
				"Created":    humanCreated(im.Created),
				"Size":       units.HumanBytesBinary(im.Size),
			}
			if err := t.Execute(os.Stdout, data); err != nil {
				return err
			}
			fmt.Println()
		}
		return nil
	}
	fmt.Printf("%-34s  %-14s  %-14s  %-16s  %s\n",
		"REPOSITORY", "TAG", "IMAGE ID", "CREATED", "SIZE")
	for _, im := range imgs {
		repo := strings.SplitN(im.Name, ":", 2)[0]
		fmt.Printf("%-34s  %-14s  %-14s  %-16s  %s\n",
			truncate(repo, 32), tagOf(im.Name), im.ID, humanCreated(im.Created),
			units.HumanBytesBinary(im.Size))
	}
	return nil
}

func tagOf(name string) string {
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		return name[i+1:]
	}
	return "latest"
}

/* ------------------------------ inspect ---------------------------- */

func CmdInspect(argv []string) error {
	a, err := parse(argv, spec{
		"f": {kindValue}, "format": {kindValue},
		"s": {kindBool}, "size": {kindBool},
		"type": {kindValue},
	}, "inspect")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker inspect' requires at least 1 argument")
	}
	var objs []any
	for _, ref := range a.rest {
		obj, err := inspectOne(ref, a.Str("type", ""))
		if err != nil {
			return err
		}
		objs = append(objs, obj)
	}
	if f := a.Str("format", a.Str("f", "")); f != "" {
		t, err := template.New("inspect").Funcs(template.FuncMap{
			"json": func(v any) string {
				b, _ := json.Marshal(v)
				return string(b)
			},
			"split": strings.Split,
			"join":  strings.Join,
		}).Parse(f)
		if err != nil {
			return err
		}
		for _, o := range objs {
			if err := t.Execute(os.Stdout, o); err != nil {
				return err
			}
		}
		return nil
	}
	enc, _ := json.MarshalIndent(objs, "", "    ")
	fmt.Println(string(enc))
	return nil
}

func inspectOne(ref, typ string) (any, error) {
	if typ != "image" {
		if c, err := store.LoadContainer(ref); err == nil {
			c, _ = store.RefreshState(c)
			return inspectContainerView(c), nil
		}
		if typ == "container" {
			return nil, fmt.Errorf("socker: no such container: %s", ref)
		}
	}
	if typ != "container" {
		if im, err := store.LoadImage(ref); err == nil {
			return imageView(im), nil
		}
		if typ == "image" {
			return nil, fmt.Errorf("socker: no such image: %s", ref)
		}
	}
	return nil, fmt.Errorf("socker: no such object: %s", ref)
}

func inspectContainerView(c *store.Container) map[string]any {
	running := store.Alive(c)
	return map[string]any{
		"Id":       c.ID,
		"Created":  c.Created,
		"Path":     c.Path,
		"Args":     c.Args,
		"Name":     "/" + c.Name,
		"Image":    c.Image,
		"ImageID":  c.ImageID,
		"Hostname": c.Hostname,
		"State": map[string]any{
			"Status":     c.State.Status,
			"Running":    running && c.State.Paused == false,
			"Paused":     c.State.Paused,
			"Restarting": c.State.Restarting,
			"OOMKilled":  c.State.OOMKilled,
			"DiskKilled": c.State.DiskKilled,
			"Dead":       false,
			"Pid":        c.State.Pid,
			"Sid":        c.State.Sid,
			"Pgid":       c.State.Pgid,
			"ExitCode":   c.State.ExitCode,
			"Error":      c.State.Error,
			"StartedAt":  c.State.StartedAt,
			"FinishedAt": c.State.FinishedAt,
			"Health":     healthView(c),
		},
		"RestartPolicy": map[string]any{
			"Name":              c.Restart.Policy,
			"MaximumRetryCount": c.Restart.MaxRetry,
		},
		"HostConfig": map[string]any{
			"Memory":         c.HostConfig.Memory,
			"NanoCpus":       c.HostConfig.NanoCPUs,
			"CpuQuota":       c.HostConfig.CpuQuota,
			"CpuPeriod":      c.HostConfig.CpuPeriod,
			"DiskQuotaBytes": c.HostConfig.DiskBytes,
			"PidsLimit":      c.HostConfig.PidsLimit,
			"Ulimits":        c.HostConfig.Ulimits,
			"Binds":          c.HostConfig.Binds,
			"PortBindings":   c.HostConfig.PortBindings,
			"AutoRemove":     c.HostConfig.AutoRemove,
			"Privileged":     c.HostConfig.Privileged,
			"NetworkMode":    c.HostConfig.Network,
			"StopSignal":     c.HostConfig.StopSignal,
			"StopTimeout":    c.HostConfig.StopTimeout,
			"ExtraHosts":     c.HostConfig.ExtraHosts,
			"Entrypoint":     c.HostConfig.Entrypoint,
			"LogConfig":      map[string]any{"Type": "socker-json", "Timestamps": c.HostConfig.LogTimestamps},
		},
		"Config": map[string]any{
			"Hostname":     c.Hostname,
			"Env":          c.Env,
			"Cmd":          c.Cmd,
			"Image":        c.Image,
			"WorkingDir":   c.WorkingDir,
			"User":         c.User,
			"Labels":       c.Labels,
			"ExposedPorts": c.Exposed,
			"Entrypoint":   c.HostConfig.Entrypoint,
		},
		"NetworkSettings": map[string]any{
			"Ports":     c.NetworkSettings.Ports,
			"IPAddress": "127.0.0.1",
			"Networks": map[string]any{
				c.HostConfig.Network: map[string]any{
					"Driver":     "userspace",
					"IPAddress":  "127.0.0.1",
					"Isolated":   c.HostConfig.Network == "none",
					"ShareStack": true,
				},
			},
		},
		"RootfsDir": store.ContRootfs(c.ID),
		"LogPath":   store.ContLog(c.ID),
		"Platform":  map[string]any{"Architecture": storeArch(), "OS": "linux", "Rootless": true},
	}
}

func healthView(c *store.Container) any {
	if c.HostConfig.Healthcheck == nil {
		return nil
	}
	return map[string]any{
		"Status":        c.State.Health.Status,
		"FailingStreak": c.State.Health.FailingStreak,
		"Log":           c.State.Health.Log,
	}
}

func imageView(im *store.Image) map[string]any {
	return map[string]any{
		"Id":           im.ID,
		"RepoTags":     im.RepoTags,
		"Digest":       im.Digest,
		"Parent":       "",
		"Created":      im.Created,
		"Architecture": im.Arch,
		"Os":           im.OS,
		"Size":         im.Size,
		"RootfsSHA":    im.RootfsSHA,
		"Config": map[string]any{
			"Env":          im.Config.Env,
			"Cmd":          im.Config.Cmd,
			"Entrypoint":   im.Config.Entrypoint,
			"WorkingDir":   im.Config.WorkingDir,
			"User":         im.Config.User,
			"Labels":       im.Config.Labels,
			"ExposedPorts": im.Config.ExposedPorts,
			"StopSignal":   im.Config.StopSignal,
			"Volumes":      im.Config.Volumes,
		},
		"RootfsDir": store.ImageDir(im.Name),
	}
}

func storeArch() string {
	if im := store.ListImages(); len(im) > 0 {
		return im[0].Arch
	}
	return "x86_64"
}

/* ------------------------------- logs ------------------------------ */

func CmdLogs(argv []string) error {
	a, err := parse(argv, spec{
		"f": {kindBool}, "follow": {kindBool},
		"t": {kindBool}, "timestamps": {kindBool},
		"tail":  {kindValue},
		"since": {kindValue}, "until": {kindValue},
		"details": {kindBool},
	}, "logs")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker logs' requires at least 1 argument")
	}
	c, err := store.LoadContainer(a.rest[0])
	if err != nil {
		return err
	}
	var tail int
	if v := a.Str("tail", ""); v != "" && v != "all" {
		tail, _ = strconv.Atoi(v)
	}
	return followLogs(c.ID, tail, a.Bool("f"), a.Bool("t"))
}

// followLogs tails the container log file (docker logs behavior).
func followLogs(id string, tail int, follow, timestamps bool) error {
	path := store.ContLog(id)
	var f *os.File
	var err error
	offset := int64(0)
	for {
		f, err = os.Open(path)
		if err != nil {
			if _, statErr := os.Stat(store.ContainerDir(id)); statErr != nil {
				return fmt.Errorf("socker: container %s was removed", id)
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		break
	}
	defer f.Close()

	if tail > 0 {
		data, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(string(data), "\n")
			if len(lines) > tail {
				lines = lines[len(lines)-tail:]
			}
			for _, l := range lines {
				printLogLine(l, timestamps)
			}
			st, _ := f.Stat()
			offset = st.Size()
		}
	} else {
		st, _ := f.Stat()
		offset = st.Size()
		if offset > 0 {
			r := bufio.NewReader(io.NewSectionReader(f, 0, offset))
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					break
				}
				printLogLine(strings.TrimSuffix(l, "\n"), timestamps)
			}
		}
	}

	if !follow {
		return nil
	}
	for {
		time.Sleep(300 * time.Millisecond)
		if _, err := os.Stat(store.ContainerDir(id)); err != nil {
			return nil // container removed
		}
		st, err := f.Stat()
		if err != nil {
			continue
		}
		if st.Size() > offset {
			r := bufio.NewReader(io.NewSectionReader(f, offset, st.Size()-offset))
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					break
				}
				printLogLine(strings.TrimSuffix(l, "\n"), timestamps)
			}
			offset = st.Size()
		}
		c, err := store.LoadContainer(id)
		if err == nil && (c.State.Status == "exited" || c.State.Status == "created") {
			// one last read then exit when not running
		}
	}
}

func printLogLine(l string, timestamps bool) {
	if l == "" {
		return
	}
	if timestamps {
		ts := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
		fmt.Printf("%s %s\n", ts, l)
		return
	}
	fmt.Println(l)
}

/* ------------------------------- top ------------------------------- */

func CmdTop(argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("socker: 'socker top' requires an argument")
	}
	c, err := store.LoadContainer(argv[0])
	if err != nil {
		return err
	}
	if !store.Alive(c) {
		return fmt.Errorf("socker: container %s is not running", argv[0])
	}
	sid := c.State.Sid
	if sid <= 0 {
		sid = c.State.Pid
	}
	fmt.Printf("%-8s %-8s %-8s %-6s %-12s %s\n", "UID", "PID", "PPID", "C", "STIME", "CMD")
	for _, pid := range engine.SessionMembers(sid) {
		ppid, _, _, ok := procStat(pid)
		if !ok {
			continue
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		cmd := strings.ReplaceAll(string(cmdline), "\x00", " ")
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}
		fmt.Printf("%-8s %-8d %-8d %-6s %-12s %s\n", strconv.Itoa(os.Getuid()), pid, ppid, "0", "-", truncate(cmd, 60))
	}
	return nil
}

func procStat(pid int) (ppid, pgid, sid int, ok bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, false
	}
	s := string(data)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return 0, 0, 0, false
	}
	f := strings.Fields(s[i+2:])
	if len(f) < 4 {
		return 0, 0, 0, false
	}
	ppid, _ = strconv.Atoi(f[1])
	pgid, _ = strconv.Atoi(f[2])
	sid, _ = strconv.Atoi(f[3])
	return ppid, pgid, sid, true
}

/* ------------------------------ stats ------------------------------ */

func CmdStats(argv []string) error {
	a, err := parse(argv, spec{
		"a": {kindBool}, "all": {kindBool},
		"no-stream": {kindBool},
		"format":    {kindValue},
	}, "stats")
	if err != nil {
		return err
	}
	containers := store.ListContainers()
	var out []*store.Container
	for _, c := range containers {
		c, _ = store.RefreshState(c)
		if c.State.Status == "running" || c.State.Status == "paused" {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		fmt.Printf("%-20s %-12s %-10s %-8s\n", "CONTAINER ID", "NAME", "CPU %", "MEM USAGE")
		return nil
	}
	fmt.Printf("%-20s %-16s %10s %18s\n", "CONTAINER ID", "NAME", "CPU %", "MEM USAGE / LIMIT")
	snapshot := func() map[string][2]uint64 {
		m := map[string][2]uint64{}
		for _, c := range out {
			sid := c.State.Sid
			if sid <= 0 {
				sid = c.State.Pid
			}
			var cpu, mem uint64
			for _, pid := range engine.SessionMembers(sid) {
				cpu += procTicks(pid)
				mem += procPssBytes(pid)
			}
			m[c.ID] = [2]uint64{cpu, mem}
		}
		return m
	}
	prev := snapshot()
	tick := func() {
		for _, c := range out {
			sid := c.State.Sid
			if sid <= 0 {
				sid = c.State.Pid
			}
			var cpu, mem uint64
			for _, pid := range engine.SessionMembers(sid) {
				cpu += procTicks(pid)
				mem += procPssBytes(pid)
			}
			p := prev[c.ID]
			cpuPct := 0.0
			if cpu > p[0] {
				cpuPct = float64(cpu-p[0]) / float64(100) // ticks are 10ms jiffies per core
			}
			fmt.Printf("%-20s %-16s %9.1f%% %18s\n", c.ID, c.Name, cpuPct,
				units.HumanBytesBinary(int64(mem)))
		}
	}
	if a.Bool("no-stream") {
		time.Sleep(1 * time.Second)
		cur := snapshot()
		for _, c := range out {
			sid := c.State.Sid
			if sid <= 0 {
				sid = c.State.Pid
			}
			var cpu, mem uint64
			for _, pid := range engine.SessionMembers(sid) {
				cpu += procTicks(pid)
				mem += procPssBytes(pid)
			}
			p := cur[c.ID]
			_ = p
			_ = cpu
			fmt.Printf("%-20s %-16s %9s %18s\n", c.ID, c.Name, "-",
				units.HumanBytesBinary(int64(mem)))
		}
		return nil
	}
	for {
		tick()
		prev = snapshot()
		time.Sleep(1 * time.Second)
	}
}

// procTicks returns cumulative utime+stime in jiffies (10ms each usually).
func procTicks(pid int) uint64 {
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

// procPssBytes reads PSS from smaps_rollup (same metric as memlimit).
func procPssBytes(pid int) uint64 {
	f, err := os.Open(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Pss:") {
			kb, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "Pss:")), 10, 64)
			return kb * 1024
		}
	}
	return 0
}

/* ------------------------------- port ------------------------------ */

func CmdPort(argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("socker: 'socker port' requires an argument")
	}
	c, err := store.LoadContainer(argv[0])
	if err != nil {
		return err
	}
	private := ""
	if len(argv) > 1 {
		private = argv[1]
	}
	for _, b := range c.NetworkSettings.Ports {
		if private != "" && fmt.Sprintf("%d/%s", b.ContPort, b.Proto) != private &&
			fmt.Sprintf("%d", b.ContPort) != private {
			continue
		}
		fmt.Printf("%d/%s -> %s:%d\n", b.ContPort, b.Proto, b.HostIP, b.HostPort)
	}
	return nil
}

/* ------------------------------ events ----------------------------- */

func CmdEvents(argv []string) error {
	a, err := parse(argv, spec{
		"filter": {kindSlice}, "f": {kindSlice},
		"since": {kindValue}, "until": {kindValue},
		"format": {kindValue},
	}, "events")
	if err != nil {
		return err
	}
	f, err := os.Open(store.EventsFile())
	var offset int64
	_ = offset
	if err != nil {
		if a.Str("until", "") != "" {
			return nil
		}
		// stream from now on
	}
	if f != nil {
		defer f.Close()
		r := bufio.NewReader(io.NewSectionReader(f, offset, 1<<62))
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				break
			}
			printEvent(l)
		}
	}
	for {
		time.Sleep(500 * time.Millisecond)
		nf, err := os.Open(store.EventsFile())
		if err != nil {
			continue
		}
		st, _ := nf.Stat()
		if st.Size() > offset {
			r := bufio.NewReader(io.NewSectionReader(nf, offset, st.Size()-offset))
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					break
				}
				printEvent(l)
			}
			offset = st.Size()
		}
		nf.Close()
		if u := a.Str("until", ""); u != "" {
			return nil
		}
	}
}

func printEvent(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	var ev struct {
		Status string `json:"status"`
		ID     string `json:"id"`
		From   string `json:"from"`
		Time   string `json:"time"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	fmt.Printf("%s %s %s (image=%s)\n", ev.Time, ev.Status, ev.ID, ev.From)
}

/* ----------------------------- history ----------------------------- */

func CmdHistory(argv []string) error {
	a, err := parse(argv, spec{"q": {kindBool}, "quiet": {kindBool}, "no-trunc": {kindBool}, "format": {kindValue}}, "history")
	if err != nil {
		return err
	}
	if len(a.rest) == 0 {
		return fmt.Errorf("socker: 'socker history' requires an argument")
	}
	im, err := store.LoadImage(a.rest[0])
	if err != nil {
		return err
	}
	if a.Bool("q") {
		fmt.Println(im.ID)
		return nil
	}
	fmt.Printf("%-16s %-28s %-20s %s\n", "IMAGE", "CREATED BY", "CREATED", "SIZE")
	cmd := "<socker image layer>"
	if len(im.Config.Cmd) > 0 {
		cmd = strings.Join(im.Config.Cmd, " ")
	}
	fmt.Printf("%-16s %-28s %-20s %s\n", im.ID, truncate(cmd, 26), humanCreated(im.Created), units.HumanBytesBinary(im.Size))
	return nil
}

/* -------------------------------- df ------------------------------- */

func CmdDF(argv []string) error {
	_, _ = parse(argv, spec{}, "df")
	_, err := parse(argv, spec{"verbose": {kindBool}, "format": {kindValue}}, "df")
	_ = err
	var imgSize, contSize int64
	imgs := store.ListImages()
	for _, im := range imgs {
		imgSize += dirSize(store.ImageDir(im.Name))
	}
	cons := store.ListContainers()
	for _, c := range cons {
		contSize += dirSize(store.ContainerDir(c.ID))
	}
	fmt.Printf("%-20s %14s %14s %14s\n", "TYPE", "TOTAL", "ACTIVE", "SIZE")
	fmt.Printf("%-20s %14d %14d %14s\n", "Images", len(imgs), len(imgs), units.HumanBytesBinary(imgSize))
	fmt.Printf("%-20s %14d %14d %14s\n", "Containers", len(cons), runningCount(cons), units.HumanBytesBinary(contSize))
	return nil
}

func runningCount(list []*store.Container) int {
	n := 0
	for _, c := range list {
		c2, _ := store.RefreshState(c)
		if c2.State.Status == "running" || c2.State.Status == "paused" {
			n++
		}
	}
	return n
}

func dirSize(root string) int64 {
	var total int64
	filepathWalk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

/* ----------------------------- version ----------------------------- */

func CmdVersion(argv []string) error {
	_, _ = parse(argv, spec{"format": {kindValue}}, "version")
	cfg, _ := store.LoadConfig()
	fmt.Printf("Socker version %s\n", store.Version)
	fmt.Printf("Engine: proot (rootless, userspace networking)\n")
	proot, err := store.Binary("proot")
	if err == nil {
		out, _ := execOutput(proot, "--version")
		ver := "proot v?"
		for _, f := range strings.Fields(out) {
			if strings.HasPrefix(f, "v5.") || strings.HasPrefix(f, "v4.") {
				ver = "proot " + f
				break
			}
		}
		fmt.Printf("proot: %s\n", ver)
	}
	reg := registry.New(cfg)
	if h, err := reg.Health(); err == nil {
		fmt.Printf("Hub: %s (%s, %s)\n", cfg.RegistryURL(), h.Service, h.Status)
	} else {
		fmt.Printf("Hub: %s (unreachable)\n", cfg.RegistryURL())
	}
	return nil
}

/* ------------------------------- info ------------------------------ */

func CmdInfo(argv []string) error {
	_, _ = parse(argv, spec{"format": {kindValue}}, "info")
	_ = store.EnsureDirs()
	imgs := store.ListImages()
	cons := store.ListContainers()
	running := runningCount(cons)
	mem := totalMem()
	cpus := numCPU()
	cfg, _ := store.LoadConfig()
	fmt.Printf("Containers: %d\n", len(cons))
	fmt.Printf(" Running: %d\n", running)
	fmt.Printf(" Paused: 0\n")
	fmt.Printf(" Stopped: %d\n", len(cons)-running)
	fmt.Printf("Images: %d\n", len(imgs))
	fmt.Printf("Socker Root Dir: %s\n", store.Dir())
	fmt.Printf("Registry: %s\n", cfg.RegistryURL())
	fmt.Printf("Storage Driver: socker-copyfs (userspace)\n")
	fmt.Printf("Isolation Engine: proot %s\n", prootShort())
	fmt.Printf("Networking: userspace relay + bind-shim (no root, no iptables)\n")
	fmt.Printf("CPU Limits: native duty-cycler (cpulimit algorithm, SIGSTOP/SIGCONT)\n")
	fmt.Printf("Memory Limits: memlimit (PSS watchdog)\n")
	fmt.Printf("Disk Limits: ulimit -f (RLIMIT_FSIZE) + total watchdog\n")
	fmt.Printf("Operating System: %s\n", uname())
	fmt.Printf("OSType: linux\n")
	fmt.Printf("Architecture: %s\n", goArch())
	fmt.Printf("CPUs: %d\n", cpus)
	fmt.Printf("Total Memory: %s\n", units.HumanBytesBinary(mem))
	fmt.Printf("Rootless Mode: true\n")
	return nil
}

/* ------------------------------ doctor ----------------------------- */

func CmdDoctor(argv []string) error {
	_, _ = parse(argv, spec{}, "doctor")
	ok := true
	check := func(name string, pass bool, detail string) {
		mark := "OK"
		if !pass {
			mark, ok = "FAIL", false
		}
		fmt.Printf("%-4s %-38s %s\n", mark, name, detail)
	}
	proot, err := store.Binary("proot")
	check("proot binary", err == nil, proot)
	testRoot, _ := os.MkdirTemp("", "socker-doctor-*")
	defer os.RemoveAll(testRoot)
	ptraceOK := false
	// proot intercepts execve via ptrace. If ptrace is allowed, an empty
	// rootfs yields the execve-not-found message (proot already traced);
	// if ptrace is blocked, proot dies with a ptrace error instead.
	errMsg := ""
	if imgs := store.ListImages(); len(imgs) > 0 {
		_, err = execOutput(proot, "-r", store.ImageDir(imgs[0].Name)+"/rootfs",
			"-b", "/proc", "-w", "/", "/bin/sh", "-c", "true")
		if err == nil {
			ptraceOK = true
		} else {
			errMsg = err.Error()
		}
	} else {
		_, _, errno := probeProot(proot, testRoot)
		ptraceOK = errno
		if !ptraceOK {
			errMsg = "no images to test with; add any image and re-run doctor"
		}
	}
	check("ptrace (proot test)", ptraceOK, "rootfs isolation via ptrace "+errMsgSuffix(errMsg))
	if !ptraceOK {
		check("ptrace (proot test)", false, "ptrace may be blocked by this VPS; "+errMsg)
	}
	rl, err := store.Binary("socker-rlimit")
	check("socker-rlimit binary", err == nil, rl)
	cl, err := store.Binary("cpulimit")
	check("cpulimit binary", err == nil, cl)
	ml, err := store.Binary("memlimit")
	check("memlimit binary", err == nil, ml)
	shim := store.ShimPath()
	_, serr := os.Stat(shim)
	check("bind-shim (privileged ports)", serr == nil, shim)
	smaps := procPssBytes(os.Getpid())
	check("memory accounting (smaps_rollup)", smaps >= 0 && fileExists("/proc/self/smaps_rollup"), "/proc/self/smaps_rollup")
	cfg, _ := store.LoadConfig()
	reg := registry.New(cfg)
	if _, err := reg.Health(); err == nil {
		check("Socker Hub reachable", true, cfg.RegistryURL())
	} else {
		check("Socker Hub reachable", false, cfg.RegistryURL())
	}
	if resolved, err := execLookPath("socker"); err == nil {
		check("socker CLI on PATH", true, resolved)
	} else {
		check("socker CLI on PATH", false, store.BinDir()+" or ~/.local/bin not on PATH")
	}
	if !ok {
		os.Exit(1)
	}
	fmt.Println("All checks passed — socker is ready.")
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

var _ = syscall.SIGTERM
