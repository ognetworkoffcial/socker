// Package store manages Socker's on-disk state: images, containers, logs.
// Everything lives under ~/.socker (no root required).
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Version is the Socker release version.
const Version = "1.0.0"

// DefaultRegistry is the Socker Hub every client talks to.
const DefaultRegistry = "https://socker.shivambroog.bond"

// Dir returns the Socker home (SOCKER_HOME override supported, docker-like
// ROOT dir).
func Dir() string {
	if v := os.Getenv("SOCKER_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".socker"
	}
	return filepath.Join(home, ".socker")
}

func BinDir() string   { return filepath.Join(Dir(), "bin") }
func ShareDir() string { return filepath.Join(Dir(), "share") }
func ImagesDir() string {
	return filepath.Join(Dir(), "images")
}
func ContainersDir() string { return filepath.Join(Dir(), "containers") }
func EventsFile() string    { return filepath.Join(Dir(), "events.jsonl") }

// Binary resolves one of Socker's bundled helper binaries (socker, proot,
// cpulimit, memlimit, socker-rlimit). Falls back to $PATH for proot.
func Binary(name string) (string, error) {
	p := filepath.Join(BinDir(), name)
	if st, err := os.Stat(p); err == nil && st.Mode()&0111 != 0 {
		return p, nil
	}
	if name == "socker" {
		if self, err := os.Executable(); err == nil {
			return self, nil
		}
	}
	// allow PATH fallback for proot/cpulimit/memlimit installed system-wide
	if name == "proot" || name == "cpulimit" || name == "memlimit" {
		for _, dir := range strings.Split(os.Getenv("PATH"), ":") {
			if dir == "" {
				continue
			}
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && st.Mode()&0111 != 0 {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("socker: helper binary %q not found at %s (run the installer again)", name, p)
}

// ShimPath returns the bind-shim shared object path.
func ShimPath() string {
	return filepath.Join(ShareDir(), "shim", "socker-bind-shim.so")
}

// Config is ~/.socker/config.json.
type Config struct {
	Registry string                     `json:"registry"`
	Auths    map[string]RegistryAuth    `json:"auths,omitempty"`
	Extras   map[string]json.RawMessage `json:"-"`
}

type RegistryAuth struct {
	Token string `json:"token"`
	Email string `json:"email,omitempty"`
}

func LoadConfig() (*Config, error) {
	c := &Config{Registry: ""}
	p := filepath.Join(Dir(), "config.json")
	if data, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("socker: invalid %s: %v", p, err)
		}
	}
	if c.Registry == "" {
		if v := os.Getenv("SOCKER_REGISTRY"); v != "" {
			c.Registry = v
		} else {
			c.Registry = DefaultRegistry
		}
	}
	return c, nil
}

// RegistryURL returns the effective hub URL: env SOCKER_REGISTRY > config > default.
func (c *Config) RegistryURL() string {
	if v := os.Getenv("SOCKER_REGISTRY"); v != "" {
		return v
	}
	if c.Registry != "" {
		return c.Registry
	}
	return DefaultRegistry
}

func (c *Config) Save() error {
	if err := os.MkdirAll(Dir(), 0755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(filepath.Join(Dir(), "config.json"), data, 0600)
}

// TokenFor returns the admin token used for push: env > stored auth.
func (c *Config) TokenFor(reg string) string {
	if v := os.Getenv("SOCKER_HUB_ADMIN_TOKEN"); v != "" {
		return v
	}
	if c.Auths != nil {
		if a, ok := c.Auths[reg]; ok && a.Token != "" {
			return a.Token
		}
	}
	return ""
}

/* ------------------------------------------------------------------ */
/* docker-like image + container state                                */
/* ------------------------------------------------------------------ */

// ImageConfig mirrors the interesting parts of a docker image Config.
type ImageConfig struct {
	Hostname     string              `json:"Hostname,omitempty"`
	Domainname   string              `json:"Domainname,omitempty"`
	User         string              `json:"User,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Entrypoint   []string            `json:"Entrypoint,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
}

// Image is a stored socker image (manifest).
type Image struct {
	Schema     string      `json:"schema"` // always "socker/1"
	Name       string      `json:"name"`   // namespace/name:tag
	ID         string      `json:"id"`     // 12-hex
	RepoTags   []string    `json:"RepoTags"`
	Digest     string      `json:"digest,omitempty"` // sha256 of hub blob
	Arch       string      `json:"architecture"`
	OS         string      `json:"os"`
	Created    string      `json:"created"` // RFC3339
	Size       int64       `json:"size"`    // uncompressed rootfs size
	Config     ImageConfig `json:"Config"`
	RootfsSHA  string      `json:"rootfs_sha256,omitempty"`
	PlainRoots bool        `json:"plain_rootfs,omitempty"` // imported without manifest
}

// PortBinding is one -p mapping.
type PortBinding struct {
	Proto      string `json:"proto"` // tcp|udp
	HostIP     string `json:"host_ip"`
	HostPort   int    `json:"host_port"`
	ContPort   int    `json:"container_port"`
	TargetPort int    `json:"target_port"` // in-container effective port (shim-remapped)
	Shim       bool   `json:"shim"`
}

// HealthState records docker-like healthcheck results.
type HealthState struct {
	Status        string        `json:"Status"` // starting|healthy|unhealthy|none
	FailingStreak int           `json:"FailingStreak"`
	Log           []HealthProbe `json:"Log,omitempty"`
}

type HealthProbe struct {
	Start    time.Time `json:"Start"`
	End      time.Time `json:"End"`
	ExitCode int       `json:"ExitCode"`
	Output   string    `json:"Output"`
}

// Container is containers/<id>/config.json — docker-inspect compatible fields.
type Container struct {
	ID         string              `json:"Id"` // 12-hex
	Name       string              `json:"Name"`
	Created    string              `json:"Created"`
	Image      string              `json:"Image"`    // hub reference
	ImageID    string              `json:"ImageID"`  // image id
	ImageDir   string              `json:"ImageDir"` // store dir of image
	Path       string              `json:"Path"`     // entrypoint[0] or cmd[0]
	Args       []string            `json:"Args"`
	Status     string              `json:"State.Status"` // legacy flat field (created|running|paused|exited)
	Cmd        []string            `json:"Cmd,omitempty"`
	Env        []string            `json:"Env,omitempty"`
	WorkingDir string              `json:"WorkingDir,omitempty"`
	User       string              `json:"User,omitempty"`
	Hostname   string              `json:"Hostname"`
	Labels     map[string]string   `json:"Labels,omitempty"`
	Exposed    map[string]struct{} `json:"ExposedPorts,omitempty"`

	State struct {
		Status     string      `json:"Status"`
		Running    bool        `json:"Running"`
		Paused     bool        `json:"Paused"`
		Restarting bool        `json:"Restarting"`
		OOMKilled  bool        `json:"OOMKilled"`
		DiskKilled bool        `json:"DiskKilled"`
		Dead       bool        `json:"Dead"`
		Pid        int         `json:"Pid"`  // session leader (memlimit/cpulimit chain)
		Sid        int         `json:"Sid"`  // session id of the chain
		Pgid       int         `json:"Pgid"` // workload process group id
		ExitCode   int         `json:"ExitCode"`
		Error      string      `json:"Error,omitempty"`
		StartedAt  string      `json:"StartedAt"`
		FinishedAt string      `json:"FinishedAt"`
		Health     HealthState `json:"Health,omitempty"`
	} `json:"State"`

	Restart struct {
		Policy   string `json:"Name"` // no|always|unless-stopped|on-failure
		MaxRetry int    `json:"MaximumRetryCount"`
		Attempts int    `json:"Attempts,omitempty"`
	} `json:"RestartPolicy"`

	HostConfig struct {
		Memory        int64            `json:"Memory"`
		NanoCPUs      int64            `json:"NanoCpus"`
		CpuQuota      int64            `json:"CpuQuota"`
		CpuPeriod     int64            `json:"CpuPeriod"`
		DiskBytes     int64            `json:"DiskQuotaBytes"` // RLIMIT_FSIZE (per file) + total watchdog
		PidsLimit     int64            `json:"PidsLimit"`
		Ulimits       map[string]int64 `json:"Ulimits,omitempty"`
		Binds         []string         `json:"Binds,omitempty"`
		PortBindings  []PortBinding    `json:"PortBindings,omitempty"`
		AutoRemove    bool             `json:"AutoRemove"`
		Privileged    bool             `json:"Privileged"`
		Network       string           `json:"NetworkMode"` // userspace|host|none
		StopSignal    string           `json:"StopSignal"`
		StopTimeout   int              `json:"StopTimeout,omitempty"`
		ExtraHosts    []string         `json:"ExtraHosts,omitempty"`
		LogTimestamps bool             `json:"LogTimestamps"`
		PublishAll    bool             `json:"PublishAllPorts"`
		Healthcheck   *HealthConfig    `json:"Healthcheck,omitempty"`
		Entrypoint    []string         `json:"Entrypoint,omitempty"`
	} `json:"HostConfig"`

	NetworkSettings struct {
		Ports []PortBinding `json:"Ports"`
	} `json:"NetworkSettings"`

	ConfigObj ImageConfig `json:"ConfigObj,omitempty"` // merged image config snapshot

	healthOn bool `json:"-"`
}

// HealthConfig mirrors docker HEALTHCHECK.
type HealthConfig struct {
	Test        []string `json:"Test,omitempty"`
	Interval    int      `json:"Interval,omitempty"` // seconds
	Timeout     int      `json:"Timeout,omitempty"`
	StartPeriod int      `json:"StartPeriod,omitempty"`
	Retries     int      `json:"Retries,omitempty"`
}

func ContainerDir(id string) string { return filepath.Join(ContainersDir(), id) }
func ContConfig(id string) string   { return filepath.Join(ContainerDir(id), "config.json") }
func ContRootfs(id string) string   { return filepath.Join(ContainerDir(id), "rootfs") }
func ContLog(id string) string      { return filepath.Join(ContainerDir(id), "log") }

func EnsureDirs() error {
	for _, d := range []string{Dir(), BinDir(), ShareDir(), ImagesDir(), ContainersDir()} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return err
		}
	}
	return nil
}

/* ------------------------------------------------------------------ */
/* atomic json helpers                                                */
/* ------------------------------------------------------------------ */

func WriteJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

/* ------------------------------------------------------------------ */
/* image store                                                        */
/* ------------------------------------------------------------------ */

// ImageKey converts a reference to a filesystem-safe directory name.
func ImageKey(ref string) string {
	k := strings.NewReplacer("/", "_", ":", "_").Replace(ref)
	k = strings.Trim(k, "_")
	if k == "" {
		k = "unnamed"
	}
	return k
}

func ImageDir(ref string) string { return filepath.Join(ImagesDir(), ImageKey(ref)) }

func SaveImage(img *Image) error {
	return WriteJSON(filepath.Join(ImageDir(img.Name), "manifest.json"), img)
}

func LoadImage(ref string) (*Image, error) {
	p := filepath.Join(ImageDir(ref), "manifest.json")
	var img Image
	if err := ReadJSON(p, &img); err != nil {
		return nil, fmt.Errorf("socker: image not found: %s", ref)
	}
	return &img, nil
}

// ListImages returns all stored images sorted by name.
func ListImages() []*Image {
	entries, _ := os.ReadDir(ImagesDir())
	var out []*Image
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var img Image
		if err := ReadJSON(filepath.Join(ImagesDir(), e.Name(), "manifest.json"), &img); err == nil {
			out = append(out, &img)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

/* ------------------------------------------------------------------ */
/* container store                                                    */
/* ------------------------------------------------------------------ */

func SaveContainer(c *Container) error {
	return WriteJSON(ContConfig(c.ID), c)
}

func LoadContainer(idOrName string) (*Container, error) {
	if c, err := loadByID(idOrName); err == nil {
		return c, nil
	}
	// try by name
	entries, _ := os.ReadDir(ContainersDir())
	var matches []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var c Container
		if err := ReadJSON(filepath.Join(ContainersDir(), e.Name(), "config.json"), &c); err != nil {
			continue
		}
		if c.Name == idOrName {
			matches = append(matches, &c)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("socker: multiple containers with name %q, use container id", idOrName)
	}
	return nil, fmt.Errorf("socker: no such container: %s", idOrName)
}

func loadByID(id string) (*Container, error) {
	var c Container
	if err := ReadJSON(ContConfig(id), &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// ListContainers returns all containers sorted by created time.
func ListContainers() []*Container {
	entries, _ := os.ReadDir(ContainersDir())
	var out []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var c Container
		if err := ReadJSON(filepath.Join(ContainersDir(), e.Name(), "config.json"), &c); err == nil {
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Created < out[j].Created
	})
	return out
}

// Alive checks whether the container chain session is still running.
func Alive(c *Container) bool {
	if c.State.Sid <= 0 {
		return c.State.Running && c.State.Pid > 0 && pidAlive(c.State.Pid)
	}
	return pidAlive(c.State.Sid)
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// kill(pid, 0) probes existence
	_, _, errno := syscall.Syscall(syscall.SYS_KILL, uintptr(pid), 0, 0)
	return errno == 0
}

// RefreshState updates Status/Running against reality and saves.
func RefreshState(c *Container) (*Container, error) {
	running := Alive(c)
	if running && c.State.Paused {
		c.State.Status = "paused"
	} else if running {
		if c.State.Status == "paused" {
			// paused but process group alive: keep paused
			c.State.Status = "paused"
		} else {
			c.State.Status = "running"
			c.State.Running = true
		}
	} else {
		if c.State.Status == "created" {
			// never started
		} else if c.State.Status == "running" || c.State.Status == "paused" || c.State.Status == "restarting" {
			c.State.Status = "exited"
			c.State.Running = false
			c.State.Paused = false
			if c.State.ExitCode == 0 {
				c.State.ExitCode = 0
			}
			if c.State.FinishedAt == "" {
				c.State.FinishedAt = nowRFC3339()
			}
		}
	}
	if err := SaveContainer(c); err != nil {
		return c, err
	}
	return c, nil
}

/* ------------------------------------------------------------------ */
/* ids and names                                                      */
/* ------------------------------------------------------------------ */

func NewID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var leftWords = []string{
	"boring", "jolly", "quirky", "eager", "brave", "calm", "clever", "dazzling",
	"eloquent", "fervent", "gallant", "gracious", "hopeful", "intrepid", "jovial",
	"keen", "lively", "modest", "noble", "peaceful", "quizzical", "relaxed",
	"sincere", "tranquil", "vibrant", "witty", "zealous", "amiable", "bold",
	"cosmic", "dapper", "dynamic", "ecstatic", "fearless", "gentle", "happy",
	"inventive", "lucid", "magical", "nifty", "optimistic", "poetic", "radiant",
	"serene", "stellar", "tender", "upbeat", "valiant", "whimsical", "zen",
}

var rightWords = []string{
	"albattani", "allen", "almeida", "archimedes", "bell", "bohr", "bose",
	"carson", "chatterjee", "cohen", "curran", "darwin", "dewdney", "easley",
	"einstein", "engelbart", "fermat", "feynman", "franklin", "galileo",
	"goldberg", "goodall", "hamilton", "hawking", "heisenberg", "hermann",
	"hopper", "hugle", "jang", "jennings", "jepsen", "johnson", "joliot",
	"jones", "kalam", "kare", "keller", "kepler", "khayyam", "knuth",
	"lamport", "leavitt", "lovelace", "lumiere", "mahavira", "maxwell",
	"mayer", "mccarthy", "mestorf", "mirzakhani", "newton", "noether",
	"panini", "pare", "pasteur", "perlman", "poitras", "raman", "ritchie",
	"rossum", "shamir", "shirley", "shockley", "sinoussi", "snyder", "swanson",
	"tesla", "torvalds", "turing", "villani", "wescoff", "williams", "wright",
}

// NewName generates a docker-like name: adjective_scientist.
func NewName() string {
	bi, _ := rand.Int(rand.Reader, big.NewInt(int64(len(leftWords))))
	li := int(bi.Int64())
	bi2, _ := rand.Int(rand.Reader, big.NewInt(int64(len(rightWords))))
	ri := int(bi2.Int64())
	return leftWords[li] + "_" + rightWords[ri]
}

func nowRFC3339() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
}

// NowRFC3339 is exported for commands.
func NowRFC3339() string { return nowRFC3339() }

/* ------------------------------------------------------------------ */
/* events                                                             */
/* ------------------------------------------------------------------ */

func EmitEvent(status, id, from string) {
	_ = os.MkdirAll(Dir(), 0755)
	f, err := os.OpenFile(EventsFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	type ev struct {
		Status string `json:"status"`
		ID     string `json:"id"`
		From   string `json:"from,omitempty"`
		Time   string `json:"time"`
	}
	b, _ := json.Marshal(ev{Status: status, ID: id, From: from, Time: nowRFC3339()})
	f.Write(b)
	f.Write([]byte("\n"))
}
