package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Container control. Dragonfly never mounts the Docker socket: it talks only
// to a socket proxy that allows container list/inspect/stats,
// start/stop/restart and image/build-cache prune. Every running container is
// listed, so new services show up on their own; svc.control=false hides one.
// Protected containers (Dragonfly and what it relies on, the tailnet, DNS and
// metrics, or svc.control=protect) are shown without buttons. Every
// action re-reads the container from Docker first. Without DOCKER_PROXY_URL
// the feature is off.
const (
	controlLabel = "svc.control" // false: hidden; protect: no buttons; true: listed even when stopped
	urlLabel     = "svc.url"     // its web page
	// On an app's main container, such as "12h": the whole app stops by itself
	// once it has run that long, so what you start for a while doesn't stay on.
	stopAfterLabel = "svc.stop-after"
	checkLabel     = "svc.check" // optional: the manifest ids a container serves
	// Docker 25+ (API 1.44) is the oldest engine Docker 29 still accepts.
	dockerAPIVersion = "/v1.44"
	statsTTL         = 15 * time.Second
	diskTTL          = 5 * time.Minute
	flashTTL         = 30 * time.Second
	// A mark this young is never cleared for a running container: its stop may still be in progress.
	markGrace = 2 * time.Minute
)

// Never stopped from the dashboard, matched by image (any registry or tag) or
// by container name or Compose service: stopping one would cut off the
// dashboard, the tailnet, DNS for your devices, or the metrics. CONTROL_PROTECT
// adds more, comma-separated.
var (
	protectedImages = []string{"dragonfly", "tailscale/tailscale", "wollomatic/socket-proxy", "tecnativa/docker-socket-proxy",
		"linuxserver/socket-proxy", "henrygd/beszel", "henrygd/beszel-agent", "adguard/adguardhome"}
	protectedNames = []string{"dragonfly", "tailscale", "socket-proxy", "beszel", "beszel-agent", "adguard-home", "adguardhome"}
	// Dragonfly's own Compose project on a server: the dashboard and its socket proxy.
	protectedProject = "dragonfly"
)

var (
	containerNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	containerVerbs  = map[string]string{"start": "started", "stop": "stopped", "restart": "restarted"}
	// Set at startup when DOCKER_PROXY_URL is configured; read by discovery.go.
	control *containerControl
)

// ── Docker API client ─────────────────────────────────────────────

type dockerClient struct {
	base   *url.URL
	client *http.Client
}

var errDockerNotFound = errors.New("no such container")

func newDockerClient(raw string) (*dockerClient, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("DOCKER_PROXY_URL must look like http://socket-proxy:2375")
	}
	switch u.Scheme {
	case "tcp", "http":
		u.Scheme = "http"
	case "https":
	default:
		return nil, fmt.Errorf("DOCKER_PROXY_URL must be http:// or tcp://, not %s://", u.Scheme)
	}
	u.Path, u.RawQuery, u.Fragment = strings.TrimRight(u.Path, "/"), "", ""
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // the socket proxy is on a private Docker network
	transport.DialContext = (&net.Dialer{Timeout: 3 * time.Second}).DialContext
	transport.MaxIdleConnsPerHost = 4
	// Per-call contexts set the deadlines: stop and prune can legitimately take a while.
	return &dockerClient{base: u, client: &http.Client{Transport: transport}}, nil
}

// call sends one request and decodes at most limit bytes of JSON into out.
func (d *dockerClient) call(ctx context.Context, method, path string, query url.Values, limit int64, out any) (int, error) {
	u := *d.base
	if path == "/_ping" {
		u.Path += path
	} else {
		u.Path += dockerAPIVersion + path
	}
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		// Never pass on transport details; the proxy address is private.
		if ctx.Err() != nil {
			return 0, errors.New("the Docker socket proxy timed out")
		}
		return 0, errors.New("can't reach the Docker socket proxy")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, errors.New("reading the Docker response failed")
	}
	if int64(len(body)) > limit {
		return resp.StatusCode, errors.New("the Docker response was too large")
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, errDockerNotFound
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed:
		return resp.StatusCode, errors.New("the socket proxy refused the request; check its allowlist")
	case resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified:
		var msg struct{ Message string }
		json.Unmarshal(body, &msg)
		if msg.Message != "" {
			return resp.StatusCode, fmt.Errorf("Docker: %s", truncate(msg.Message, 160))
		}
		return resp.StatusCode, fmt.Errorf("Docker answered HTTP %d", resp.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, errors.New("the Docker response was not valid JSON")
		}
	}
	return resp.StatusCode, nil
}

type dockerContainer struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
}

func (c dockerContainer) name() string {
	for _, n := range c.Names {
		// Linked containers also list "/other/alias"; the plain name has one slash.
		if n = strings.TrimPrefix(n, "/"); !strings.Contains(n, "/") {
			return n
		}
	}
	return ""
}

type dockerInspect struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Status    string    `json:"Status"`
		Running   bool      `json:"Running"`
		StartedAt time.Time `json:"StartedAt"`
	} `json:"State"`
	RestartCount int `json:"RestartCount"`
	Config       struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Memory    int64 `json:"Memory"`
		NanoCpus  int64 `json:"NanoCpus"`
		CPUQuota  int64 `json:"CpuQuota"`
		CPUPeriod int64 `json:"CpuPeriod"`
		// no, always, unless-stopped or on-failure
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
}

type dockerCPUStats struct {
	CPUUsage struct {
		TotalUsage  uint64   `json:"total_usage"`
		PercpuUsage []uint64 `json:"percpu_usage"`
	} `json:"cpu_usage"`
	SystemUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs  uint32 `json:"online_cpus"`
}

type dockerStats struct {
	CPU    dockerCPUStats `json:"cpu_stats"`
	PreCPU dockerCPUStats `json:"precpu_stats"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Pids struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

// cpuPercent is the share of one CPU, as docker stats shows it (can exceed 100).
func (s dockerStats) cpuPercent() (float64, uint32) {
	online := s.CPU.OnlineCPUs
	if online == 0 {
		online = uint32(len(s.CPU.CPUUsage.PercpuUsage))
	}
	if s.CPU.CPUUsage.TotalUsage < s.PreCPU.CPUUsage.TotalUsage || s.CPU.SystemUsage <= s.PreCPU.SystemUsage {
		return 0, online
	}
	cpu := float64(s.CPU.CPUUsage.TotalUsage - s.PreCPU.CPUUsage.TotalUsage)
	system := float64(s.CPU.SystemUsage - s.PreCPU.SystemUsage)
	return cpu / system * float64(online) * 100, online
}

// memoryUsed matches docker stats: usage less the reclaimable page cache.
func (s dockerStats) memoryUsed() uint64 {
	used := s.Memory.Usage
	for _, key := range []string{"inactive_file", "total_inactive_file"} { // cgroup v2, v1
		if v, ok := s.Memory.Stats[key]; ok && v < used {
			return used - v
		}
	}
	return used
}

// list returns every named container that hasn't opted out, stopped ones too.
func (d *dockerClient) list(ctx context.Context) ([]dockerContainer, error) {
	var all []dockerContainer
	if _, err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}}, 2<<20, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, c := range all {
		if c.Labels[controlLabel] != "false" && c.name() != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

// imageRepo is an image reference without registry, tag or digest:
// "ghcr.io/tailscale/tailscale:v1" and "tailscale/tailscale" are both "tailscale/tailscale".
func imageRepo(image string) string {
	image = strings.ToLower(strings.TrimSpace(image))
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	if first, rest, ok := strings.Cut(image, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		image = rest
	}
	return strings.TrimPrefix(image, "library/")
}

// isRunning is true for anything still holding resources: running, paused, restarting.
func isRunning(state string) bool {
	return state != "" && state != "exited" && state != "created" && state != "dead"
}

func (d *dockerClient) inspect(ctx context.Context, idOrName string) (dockerInspect, error) {
	var c dockerInspect
	_, err := d.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(idOrName)+"/json", nil, 512<<10, &c)
	return c, err
}

func (d *dockerClient) stats(ctx context.Context, id string) (dockerStats, error) {
	var s dockerStats
	// stream=false waits for a second sample so precpu_stats is filled in.
	_, err := d.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/stats", url.Values{"stream": {"false"}}, 256<<10, &s)
	return s, err
}

type dockerDF struct {
	LayersSize int64 `json:"LayersSize"`
	Images     []struct {
		RepoTags   []string `json:"RepoTags"`
		Size       int64    `json:"Size"`
		SharedSize int64    `json:"SharedSize"`
		Containers int64    `json:"Containers"`
	} `json:"Images"`
	BuildCache []struct {
		Size   int64 `json:"Size"`
		InUse  bool  `json:"InUse"`
		Shared bool  `json:"Shared"`
	} `json:"BuildCache"`
}

type diskUsage struct {
	ImagesBytes      int64      `json:"imagesBytes"`
	ImagesText       string     `json:"imagesText"`
	Images           int        `json:"images"`
	DanglingBytes    int64      `json:"danglingBytes"`
	DanglingText     string     `json:"danglingText"`
	Dangling         int        `json:"dangling"`
	BuildCacheBytes  int64      `json:"buildCacheBytes"`
	BuildCacheText   string     `json:"buildCacheText"`
	ReclaimableBytes int64      `json:"reclaimableBytes"`
	ReclaimableText  string     `json:"reclaimableText"`
	MeasuredAt       *time.Time `json:"measuredAt,omitempty"`
	Error            string     `json:"error,omitempty"`
}

func (d *dockerClient) diskUsage(ctx context.Context) (diskUsage, error) {
	var df dockerDF
	q := url.Values{"type": {"image", "build-cache"}} // skip the slow volume and container sizes
	if _, err := d.call(ctx, http.MethodGet, "/system/df", q, 16<<20, &df); err != nil {
		return diskUsage{}, err
	}
	u := diskUsage{ImagesBytes: df.LayersSize, Images: len(df.Images)}
	for _, img := range df.Images {
		dangling := len(img.RepoTags) == 0 || (len(img.RepoTags) == 1 && img.RepoTags[0] == "<none>:<none>")
		if dangling && img.Containers == 0 {
			u.Dangling++
			u.DanglingBytes += img.Size - max(img.SharedSize, 0)
		}
	}
	reclaimable := int64(0)
	for _, b := range df.BuildCache {
		u.BuildCacheBytes += b.Size
		if !b.InUse && !b.Shared {
			reclaimable += b.Size
		}
	}
	u.ReclaimableBytes = reclaimable + u.DanglingBytes
	u.ImagesText, u.DanglingText = formatBytes(u.ImagesBytes), formatBytes(u.DanglingBytes)
	u.BuildCacheText, u.ReclaimableText = formatBytes(u.BuildCacheBytes), formatBytes(u.ReclaimableBytes)
	return u, nil
}

// ── Stopped-from-the-dashboard marks ──────────────────────────────

// A container stopped here is "stopped by you" until it is started again. Its
// checks leave server.yml meanwhile, so alerts stay quiet.
type stoppedMark struct {
	At     time.Time `json:"at"`
	Checks []string  `json:"checks"`
	Timed  bool      `json:"timed,omitempty"` // stopped by svc.stop-after
}

type stoppedState struct {
	path string
	mu   sync.Mutex
}

func (s *stoppedState) read() map[string]stoppedMark {
	marks := map[string]stoppedMark{}
	if s == nil || s.path == "" {
		return marks
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return marks
	}
	var doc struct {
		Stopped map[string]stoppedMark `json:"stopped"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Stopped == nil {
		log.Printf("container control: ignoring unreadable state %s", s.path)
		return marks
	}
	return doc.Stopped
}

func (s *stoppedState) update(change func(map[string]stoppedMark) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	marks := s.read()
	if !change(marks) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(map[string]any{"stopped": marks}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (s *stoppedState) mark(name string, checks []string, at time.Time) error {
	return s.update(func(m map[string]stoppedMark) bool {
		m[name] = stoppedMark{At: at, Checks: checks}
		return true
	})
}

// timed notes that svc.stop-after stopped these, not you.
func (s *stoppedState) timed(names []string) {
	err := s.update(func(m map[string]stoppedMark) bool {
		changed := false
		for _, name := range names {
			if mark, ok := m[name]; ok && !mark.Timed {
				mark.Timed, changed = true, true
				m[name] = mark
			}
		}
		return changed
	})
	if err != nil {
		log.Printf("container control: %v", err)
	}
}

func (s *stoppedState) clear(name string) error {
	return s.update(func(m map[string]stoppedMark) bool {
		_, ok := m[name]
		delete(m, name)
		return ok
	})
}

// stoppedChecks is the set of check ids whose checks are paused. Empty when
// container control is off, so a leftover state file can never silence alerts.
func stoppedChecks() map[string]bool {
	out := map[string]bool{}
	if control == nil {
		return out
	}
	for _, m := range control.state.read() {
		for _, id := range m.Checks {
			out[id] = true
		}
	}
	return out
}

// checkIDs names the services a container serves: the svc.check label when
// set, otherwise its name and Compose service.
func checkIDs(name string, labels map[string]string) []string {
	if v := strings.TrimSpace(labels[checkLabel]); v != "" {
		return splitList(v)
	}
	ids := []string{name}
	if svc := labels["com.docker.compose.service"]; svc != "" && svc != name {
		ids = append(ids, svc)
	}
	return ids
}

// ── Control service ───────────────────────────────────────────────

type statsSample struct {
	at       time.Time
	cpu      float64 // % of one CPU
	cpus     float64 // CPUs available to the container (limit or host)
	cpuLimit float64 // 0: no limit
	memUsed  uint64
	memLimit uint64 // 0: no limit
	hostMem  uint64
	tasks    uint64
	restarts int
	started  time.Time
	err      string
}

type containerFlash struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	at      time.Time
}

type containerControl struct {
	docker  *dockerClient
	state   *stoppedState
	origin  string   // PUBLIC_URL's scheme://host, the only Origin accepted
	selfID  string   // never act on Dragonfly's own container
	protect []string // CONTROL_PROTECT: more names or images never to act on
	beszel  string
	dozzle  string
	changed func() // called after a stop mark changes (rewrites server.yml)

	mu       sync.Mutex
	samples  map[string]statsSample
	statsRun chan struct{} // closed when the running refresh finishes
	disk     diskUsage
	diskAt   time.Time
	diskRun  chan struct{}
	flash    containerFlash
}

func newContainerControl(proxyURL string) (*containerControl, error) {
	docker, err := newDockerClient(proxyURL)
	if err != nil {
		return nil, err
	}
	c := &containerControl{
		docker:  docker,
		state:   &stoppedState{path: envOr("CONTROL_STATE_FILE", "/tmp/dragonfly-control/stopped.json")},
		origin:  originOf(os.Getenv("PUBLIC_URL")),
		beszel:  strings.TrimRight(safeURL(os.Getenv("BESZEL_URL")), "/"),
		dozzle:  logsLink(),
		protect: splitList(strings.ToLower(os.Getenv("CONTROL_PROTECT"))),
		samples: map[string]statsSample{},
		changed: kickServer,
	}
	// Docker sets a container's hostname to its short id unless told otherwise.
	if h, err := os.Hostname(); err == nil && regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(h) {
		c.selfID = h
	}
	return c, nil
}

// protected reports whether a container is shown without buttons.
func (c *containerControl) protected(id, name, image string, labels map[string]string) bool {
	if labels[controlLabel] == "protect" || labels["com.docker.compose.project"] == protectedProject {
		return true
	}
	if c.selfID != "" && strings.HasPrefix(id, c.selfID) {
		return true
	}
	repo := imageRepo(image)
	if contains(protectedImages, repo) || contains(c.protect, repo) {
		return true
	}
	for _, n := range []string{name, labels["com.docker.compose.service"]} {
		if n = strings.ToLower(n); n != "" && (contains(protectedNames, n) || contains(c.protect, n)) {
			return true
		}
	}
	return false
}

// shown: every running container, and a stopped one only if it was stopped
// here, is labelled svc.control=true or is a Dev row (meant to run: it
// restarts on its own or a manifest names it), so finished one-off jobs stay out.
func shown(name, state string, labels map[string]string, marks map[string]stoppedMark) bool {
	if labels[controlLabel] == "false" {
		return false
	}
	_, marked := marks[name]
	return isRunning(state) || marked || labels[controlLabel] == "true" || devRow(name)
}

// devRow: discovery lists this container as a row of Apps › Dev.
func devRow(name string) bool {
	snap := currentServer()
	if snap == nil {
		return false
	}
	for _, s := range snap.Services {
		if s.Container == name {
			return true
		}
	}
	return false
}

// appURL is the svc.url label, else the url of the manifest the container
// serves (by its container field, or by id).
func appURL(name string, labels map[string]string, manifests []serviceManifest) string {
	if u := safeURL(labels[urlLabel]); u != "" {
		return u
	}
	ids := checkIDs(name, labels)
	for _, m := range manifests {
		matched := m.Container != "" && (m.Container == name || m.Container == labels["com.docker.compose.service"])
		if (matched || m.Container == "" && containsFold(ids, m.ID)) && safeURL(m.URL) != "" {
			return m.URL
		}
	}
	return ""
}

// logsLink is DOZZLE_URL, or /logs when the gateway serves Dozzle itself
// (LOGS_UPSTREAM): behind Google login, unlike Dozzle's own address.
func logsLink() string {
	if u := strings.TrimRight(safeURL(os.Getenv("DOZZLE_URL")), "/"); u != "" {
		return u
	}
	if safeURL(strings.TrimSpace(os.Getenv("LOGS_UPSTREAM"))) != "" {
		return "/logs"
	}
	return ""
}

// links gives the Metrics and Logs addresses: BESZEL_URL and logsLink when
// set, otherwise the url of the manifest whose role is "metrics" or "logs".
func (c *containerControl) links(manifests []serviceManifest) (metrics, logs string) {
	metrics, logs = c.beszel, c.dozzle
	for _, m := range manifests {
		u := strings.TrimRight(safeURL(m.URL), "/")
		switch {
		case m.Role == "metrics" && metrics == "":
			metrics = u
		case m.Role == "logs" && logs == "":
			logs = u
		}
	}
	return metrics, logs
}

func originOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

var pagePathRE = regexp.MustCompile(`^/[a-z0-9-]*$`)

// returnPath sends a form back to the dashboard page it came from, never elsewhere.
func (c *containerControl) returnPath(referer string) string {
	u, err := url.Parse(referer)
	if err == nil && originOf(referer) == c.origin && c.origin != "" && pagePathRE.MatchString(u.Path) {
		return u.Path
	}
	return "/apps"
}

func (c *containerControl) setFlash(ok bool, format string, args ...any) {
	c.mu.Lock()
	c.flash = containerFlash{OK: ok, Message: fmt.Sprintf(format, args...), at: time.Now()}
	c.mu.Unlock()
}

// refreshStats measures the given running containers, at most four at a time.
// Callers share one refresh; the returned channel closes when it is done.
func (c *containerControl) refreshStats(ids []string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.statsRun != nil {
		return c.statsRun
	}
	done := make(chan struct{})
	c.statsRun = done
	go func() {
		defer func() {
			c.mu.Lock()
			c.statsRun = nil
			c.mu.Unlock()
			close(done)
		}()
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			sem <- struct{}{}
			go func(id string) {
				defer func() { <-sem; wg.Done() }()
				s := c.measure(id)
				c.mu.Lock()
				c.samples[id] = s
				c.mu.Unlock()
			}(id)
		}
		wg.Wait()
	}()
	return done
}

func (c *containerControl) measure(id string) statsSample {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	s := statsSample{at: time.Now()}
	info, err := c.docker.inspect(ctx, id)
	if err != nil {
		s.err = err.Error()
		return s
	}
	s.restarts, s.started = info.RestartCount, info.State.StartedAt
	st, err := c.docker.stats(ctx, id)
	if err != nil {
		s.err = err.Error()
		return s
	}
	var online uint32
	s.cpu, online = st.cpuPercent()
	s.cpus = float64(online)
	switch {
	case info.HostConfig.NanoCpus > 0:
		s.cpuLimit = float64(info.HostConfig.NanoCpus) / 1e9
	case info.HostConfig.CPUQuota > 0 && info.HostConfig.CPUPeriod > 0:
		s.cpuLimit = float64(info.HostConfig.CPUQuota) / float64(info.HostConfig.CPUPeriod)
	}
	if s.cpuLimit > 0 {
		s.cpus = s.cpuLimit
	}
	s.memUsed, s.hostMem, s.tasks = st.memoryUsed(), st.Memory.Limit, st.Pids.Current
	if info.HostConfig.Memory > 0 {
		s.memLimit = uint64(info.HostConfig.Memory)
	}
	return s
}

func (c *containerControl) refreshDisk() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.diskRun != nil {
		return c.diskRun
	}
	done := make(chan struct{})
	c.diskRun = done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		u, err := c.docker.diskUsage(ctx)
		at := time.Now()
		c.mu.Lock()
		if err != nil {
			c.disk.Error = err.Error() // keep the last totals
		} else {
			u.MeasuredAt = &at
			c.disk = u
		}
		c.diskAt, c.diskRun = at, nil
		c.mu.Unlock()
		close(done)
	}()
	return done
}

type containerRow struct {
	Name         string     `json:"name"`
	Image        string     `json:"image"`
	State        string     `json:"state"`  // Docker's: running, exited, restarting…
	Status       string     `json:"status"` // e.g. "Up 3 hours"
	Running      bool       `json:"running"`
	Protected    bool       `json:"protected"` // shown without buttons
	StoppedByYou bool       `json:"stoppedByYou"`
	StopAfter    string     `json:"stopAfter,omitempty"` // svc.stop-after, when it is valid
	TimedOut     bool       `json:"timedOut,omitempty"`  // stopped by it
	URL          string     `json:"url,omitempty"`
	LogsURL      string     `json:"logsUrl,omitempty"`
	Measured     bool       `json:"measured"`
	MemUsed      uint64     `json:"memUsed"`
	MemLimit     uint64     `json:"memLimit"`
	MemBar       int        `json:"memBar"`
	MemText      string     `json:"memText"`
	CPUPercent   float64    `json:"cpuPercent"`
	CPUBar       int        `json:"cpuBar"`
	CPUText      string     `json:"cpuText"`
	Unlimited    bool       `json:"unlimited"`
	Digest       string     `json:"digest,omitempty"` // the image's full digest or id
	Tasks        uint64     `json:"tasks,omitempty"`
	Restarts     int        `json:"restarts"`
	StartedAt    *time.Time `json:"startedAt,omitempty"`
}

// imageDigest is the digest an image is pinned to, else the id of the image the
// container runs, without "sha256:".
func imageDigest(c dockerContainer) string {
	id := c.ImageID
	if _, pinned, ok := strings.Cut(c.Image, "@"); ok {
		id = pinned
	}
	return strings.TrimPrefix(id, "sha256:")
}

type containersResponse struct {
	Containers []containerRow  `json:"containers"`
	Disk       diskUsage       `json:"disk"`
	Flash      *containerFlash `json:"flash,omitempty"`
	MetricsURL string          `json:"metricsUrl,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// snapshot answers within Glance's five-second budget: the list is always
// fresh, measurements are at most statsTTL old and refreshed in the background.
func (c *containerControl) snapshot(ctx context.Context) (containersResponse, error) {
	listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	all, err := c.docker.list(listCtx)
	if err != nil {
		return containersResponse{Containers: []containerRow{}}, err
	}
	c.reconcile(all)
	marks := c.state.read()
	var list []dockerContainer
	for _, ct := range all {
		if shown(ct.name(), ct.State, ct.Labels, marks) {
			list = append(list, ct)
		}
	}
	var stale, running []string
	cold := false
	now := time.Now()
	c.mu.Lock()
	// Only the first view after a start waits for figures. A container that just
	// started shows its own as soon as they are there, without holding up the rest.
	cold = len(c.samples) == 0
	for _, ct := range list {
		if !isRunning(ct.State) {
			continue
		}
		running = append(running, ct.ID)
		s, ok := c.samples[ct.ID]
		if !ok || now.Sub(s.at) > statsTTL {
			stale = append(stale, ct.ID)
		}
	}
	diskCold, diskStale := c.diskAt.IsZero(), now.Sub(c.diskAt) > diskTTL
	c.mu.Unlock()
	if len(stale) > 0 {
		done := c.refreshStats(running)
		if cold {
			select {
			case <-done:
			case <-time.After(2500 * time.Millisecond):
			case <-ctx.Done():
			}
		}
	}
	if diskStale {
		done := c.refreshDisk()
		if diskCold {
			select {
			case <-done:
			case <-time.After(800 * time.Millisecond):
			case <-ctx.Done():
			}
		}
	}
	var manifests []serviceManifest
	if snap := currentServer(); snap != nil {
		manifests = snap.Manifests
	}
	beszel, dozzle := c.links(manifests)
	resp := containersResponse{Containers: make([]containerRow, 0, len(list)), MetricsURL: beszel}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ct := range list {
		name := ct.name()
		row := containerRow{Name: name, Image: ct.Image, State: ct.State, Status: ct.Status, Running: isRunning(ct.State),
			Protected: c.protected(ct.ID, name, ct.Image, ct.Labels), URL: appURL(name, ct.Labels, manifests), Digest: imageDigest(ct)}
		mark, marked := marks[name]
		row.StoppedByYou = marked && !mark.Timed && !row.Running
		row.TimedOut = marked && mark.Timed && !row.Running
		if after := stopAfter(ct.Labels); after > 0 && !row.Protected {
			row.StopAfter = strings.TrimSuffix(after.Truncate(time.Minute).String(), "0s") // 1h30m
			if after%time.Hour == 0 {
				row.StopAfter = fmt.Sprintf("%dh", after/time.Hour)
			}
		}
		if dozzle != "" && len(ct.ID) >= 12 {
			row.LogsURL = dozzle + "/container/" + ct.ID[:12]
		}
		if s, ok := c.samples[ct.ID]; ok && row.Running && s.err == "" {
			row.Measured = true
			row.MemUsed, row.MemLimit, row.CPUPercent = s.memUsed, s.memLimit, s.cpu
			row.Unlimited = s.memLimit == 0
			row.Tasks, row.Restarts = s.tasks, s.restarts
			if !s.started.IsZero() {
				row.StartedAt = &s.started
			}
			memOf := s.memLimit
			if memOf == 0 {
				memOf = s.hostMem
			}
			row.MemBar = percentBar(float64(s.memUsed), float64(memOf))
			row.CPUBar = percentBar(s.cpu, s.cpus*100)
			switch {
			case s.memLimit > 0:
				row.MemText = formatBytes(int64(s.memUsed)) + " of " + formatBytes(int64(s.memLimit))
			case s.hostMem > 0:
				row.MemText = formatBytes(int64(s.memUsed)) + " · no limit"
			default:
				row.MemText = formatBytes(int64(s.memUsed))
			}
			row.CPUText = fmt.Sprintf("%.1f%%", s.cpu)
			if s.cpuLimit > 0 {
				row.CPUText += " of " + strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", s.cpuLimit), "0"), ".") + " CPU"
			} else {
				row.CPUText += " · no limit"
			}
		}
		resp.Containers = append(resp.Containers, row)
	}
	// Forget measurements of containers that stopped or went away.
	for id := range c.samples {
		if !contains(running, id) {
			delete(c.samples, id)
		}
	}
	sort.SliceStable(resp.Containers, func(i, j int) bool {
		return strings.ToLower(resp.Containers[i].Name) < strings.ToLower(resp.Containers[j].Name)
	})
	resp.Disk = c.disk
	if c.flash.Message != "" && time.Since(c.flash.at) < flashTTL {
		f := c.flash
		resp.Flash = &f
	}
	return resp, nil
}

// reconcile clears the mark of a container that is running again, however it
// was started, so its checks and alerts come back.
func (c *containerControl) reconcile(list []dockerContainer) {
	marks := c.state.read()
	if len(marks) == 0 {
		return
	}
	cleared := false
	for _, ct := range list {
		name := ct.name()
		if m, ok := marks[name]; ok && ct.State == "running" && time.Since(m.At) > markGrace {
			if err := c.state.clear(name); err != nil {
				log.Printf("container control: %v", err)
				continue
			}
			log.Printf("container control: %s is running again; its checks resume", name)
			cleared = true
		}
	}
	if cleared && c.changed != nil {
		c.changed()
	}
}

// watch keeps marks honest even when nobody opens the dashboard.
func (c *containerControl) watch(every time.Duration) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		list, err := c.docker.list(ctx)
		cancel()
		if err == nil {
			c.reconcile(list)
			c.stopOverdue(context.Background(), list)
		}
		time.Sleep(every)
	}
}

// stopAfter reads svc.stop-after; 0: none, or not a length of time.
func stopAfter(labels map[string]string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(labels[stopAfterLabel]))
	if err != nil || d < time.Minute {
		return 0
	}
	return d
}

// stopOverdue stops every app that has run longer than its svc.stop-after. It
// goes through the same checks and marks as the Stop button, so nothing alerts.
func (c *containerControl) stopOverdue(ctx context.Context, list []dockerContainer) {
	for _, ct := range list {
		after, name := stopAfter(ct.Labels), ct.name()
		if after == 0 || ct.State != "running" || c.protected(ct.ID, name, ct.Image, ct.Labels) {
			continue
		}
		inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		info, err := c.docker.inspect(inspectCtx, ct.ID)
		cancel()
		if err != nil || info.State.StartedAt.IsZero() || time.Since(info.State.StartedAt) < after {
			continue
		}
		if names, err := c.stopWhole(ctx, name); err != nil {
			log.Printf("container control: %s has run longer than %s, but couldn't be stopped: %v", name, after, err)
		} else {
			c.state.timed(names)
			log.Printf("container control: stopped %s after %s (%s)", strings.Join(names, ", "), after, stopAfterLabel)
		}
	}
}

// stopWhole stops the app a container is the main one of, or else only the
// container, and returns the names of what it stopped.
func (c *containerControl) stopWhole(ctx context.Context, name string) ([]string, error) {
	names := []string{name}
	if snap := currentServer(); snap != nil {
		for _, app := range groupApps(snap.Services) {
			if main := snap.Services[app.Main]; main.Container == name {
				for _, i := range app.Parts {
					if part := snap.Services[i].Container; part != "" && isRunning(snap.Containers[part].State) {
						names = append(names, part)
					}
				}
				_, err := c.actApp(ctx, main.ID, "stop")
				return names, err
			}
		}
	}
	_, err := c.act(ctx, name, "stop")
	return names, err
}

var (
	errInvalidAction   = errors.New("unknown container or action")
	errNotControllable = errors.New("not a controllable container")
	errProtected       = fmt.Errorf("%w: it is protected; stop it on the server if you must", errNotControllable)
	errNoContainer     = errors.New("no such container")
)

// act re-reads the container from Docker and acts only on the exact name, by
// id, when the widget would offer the button: shown, and not protected. It
// returns the message to show.
func (c *containerControl) act(ctx context.Context, name, action string) (string, error) {
	if !containerNameRE.MatchString(name) || containerVerbs[action] == "" {
		return "", errInvalidAction
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	info, err := c.docker.inspect(inspectCtx, name)
	cancel()
	if errors.Is(err, errDockerNotFound) {
		return "", errNoContainer
	}
	if err != nil {
		return "", err
	}
	// Docker also resolves id prefixes; insist on the exact name.
	labels := info.Config.Labels
	if strings.TrimPrefix(info.Name, "/") != name || info.ID == "" || !shown(name, info.State.Status, labels, c.state.read()) {
		return "", errNotControllable
	}
	if c.protected(info.ID, name, info.Config.Image, labels) {
		return "", errProtected
	}
	if action == "stop" {
		// Mark first, so the check is gone before Gatus can see it fail.
		if err := c.state.mark(name, checkIDs(name, info.Config.Labels), time.Now()); err != nil {
			return "", fmt.Errorf("saving the stop mark failed: %v", err)
		}
		c.changed()
	}
	actCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	status, err := c.docker.call(actCtx, http.MethodPost, "/containers/"+url.PathEscape(info.ID)+"/"+action, nil, 64<<10, nil)
	if err != nil {
		if action == "stop" && !strings.Contains(err.Error(), "timed out") {
			c.state.clear(name) // it is still running; let its checks resume
			c.changed()
		}
		return "", err
	}
	c.mu.Lock()
	delete(c.samples, info.ID)
	c.mu.Unlock()
	if action != "stop" {
		if err := c.state.clear(name); err != nil {
			log.Printf("container control: %v", err)
		}
		c.changed()
	}
	if status == http.StatusNotModified {
		if action == "stop" {
			return name + " was already stopped", nil
		}
		return name + " was already running", nil
	}
	if action == "stop" {
		return name + " stopped · its checks pause until you start it", nil
	}
	return name + " " + containerVerbs[action], nil
}

func (c *containerControl) prune(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var build struct {
		SpaceReclaimed int64 `json:"SpaceReclaimed"`
	}
	if _, err := c.docker.call(ctx, http.MethodPost, "/build/prune", nil, 4<<20, &build); err != nil {
		return "", fmt.Errorf("build cache: %v", err)
	}
	var images struct {
		ImagesDeleted  []map[string]string `json:"ImagesDeleted"`
		SpaceReclaimed int64               `json:"SpaceReclaimed"`
	}
	filters, _ := json.Marshal(map[string][]string{"dangling": {"true"}})
	if _, err := c.docker.call(ctx, http.MethodPost, "/images/prune", url.Values{"filters": {string(filters)}}, 4<<20, &images); err != nil {
		return "", fmt.Errorf("images: %v", err)
	}
	c.mu.Lock()
	c.diskAt = time.Time{} // measure again on the next view
	c.mu.Unlock()
	return fmt.Sprintf("Reclaimed %s · build cache %s, dangling images %s",
		formatBytes(build.SpaceReclaimed+images.SpaceReclaimed), formatBytes(build.SpaceReclaimed), formatBytes(images.SpaceReclaimed)), nil
}

// handleContainers serves the container list on the private bridge port; /dev
// joins it to the Dev rows.
func handleContainers(w http.ResponseWriter, r *http.Request) {
	if control == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "container control is off"})
		return
	}
	resp, err := control.snapshot(r.Context())
	if err != nil {
		resp.Error = err.Error()
		writeJSON(w, http.StatusBadGateway, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── Helpers ───────────────────────────────────────────────────────

func percentBar(value, of float64) int {
	if of <= 0 || value <= 0 {
		return 0
	}
	p := int(value/of*100 + 0.5)
	return max(1, min(p, 100)) // a visible sliver for anything measured
}

func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= unit
		suffix = s
		if value < unit {
			break
		}
	}
	if value >= 10 {
		return fmt.Sprintf("%.0f %s", value, suffix)
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
