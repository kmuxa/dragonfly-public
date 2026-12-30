package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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

// Server discovery: everything that runs on the server Dragonfly runs on,
// for Apps › Dev. Three sources become one row per service:
//
//   - Docker: every container the socket proxy lists (needs DOCKER_PROXY_URL);
//   - service manifests: *.json files that installers drop into SERVICES_DIR;
//   - host facts: the state of manifest units and loopback health checks,
//     which the host timer (deploy/server/facts.py) writes to FACTS_FILE.
//
// Each row gets at most one Gatus check, all in server.yml, which is rewritten
// only when its content changes.
const (
	serverFile     = "server.yml"
	manifestSchema = 1
	// The host timer writes facts every minute; older ones mean it stopped.
	factsMaxAge = 3 * time.Minute
	// A container list older than this means the socket proxy stopped answering.
	containersMaxAge = 3 * time.Minute

	alertLabel  = "svc.alert"  // true/false: alert when it is down (default: by restart policy)
	groupLabel  = "svc.group"  // the heading it appears under in Dev
	healthLabel = "svc.health" // an http(s) URL to check instead of the container state
	parentLabel = "svc.parent" // the id of the service it belongs to, whose card shows it
	iconLabel   = "svc.icon"   // si:, di:, sh: or mdi: name, or a URL
	nameLabel   = "svc.name"   // how it is written on its card
	appLabel    = "svc.app"    // on an app's main container: how the app is written, when svc.name names only that part
)

var (
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	unitRE = regexp.MustCompile(`^(user|system):[A-Za-z0-9@._-]{1,200}\.(service|timer|socket|mount|path)$`)
)

// serviceManifest is one file in SERVICES_DIR. Unknown keys are ignored, so
// installers can add fields. It holds no secrets.
type serviceManifest struct {
	Schema      int    `json:"schema"`
	ID          string `json:"id"`
	Description string `json:"description"`
	Group       string `json:"group"`     // optional heading; default: the server's name
	URL         string `json:"url"`       // its web page (Open)
	HealthURL   string `json:"healthUrl"` // http(s); a loopback address is checked by the host timer
	Unit        string `json:"unit"`      // optional systemd unit: user:name.service or system:name.service
	Container   string `json:"container"` // optional container name or Compose service it runs as
	Network     string `json:"network"`   // Docker network its healthUrl resolves on (read by install.sh)
	Icon        string `json:"icon"`      // si:/di:/sh:/mdi: name or URL; default di:<id>
	Role        string `json:"role"`      // "metrics" or "logs": its url is the Metrics or Logs link of Dev rows
	Alert       *bool  `json:"alert"`     // alert when it is down; default: yes for units and health checks
	Name        string `json:"name"`      // how it is written on its card; default: from the id
	Parent      string `json:"parent"`    // the id of the service it belongs to: shown inside that card
	Version     string `json:"version"`   // shown on its card
	Path        string `json:"path"`      // its folder, whose size the host timer measures
	// Figures for its card, read every minute from an address on this server.
	Stats *statsSource `json:"stats"`
}

// readManifests reads every *.json in dir, in name order. A bad file is
// skipped and reported, never the whole folder.
func readManifests(dir string) ([]serviceManifest, []string) {
	if dir == "" {
		return nil, nil
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(paths)
	var out []serviceManifest
	var problems []string
	ids := map[string]bool{}
	for _, path := range paths {
		m, err := readManifest(path)
		if err == nil && ids[strings.ToLower(m.ID)] {
			err = fmt.Errorf("id %q is already used by another manifest", m.ID)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("service manifest %s rejected: %v", filepath.Base(path), err))
			continue
		}
		ids[strings.ToLower(m.ID)] = true
		out = append(out, m)
	}
	return out, problems
}

func readManifest(path string) (serviceManifest, error) {
	var m serviceManifest
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("parse: %w", err)
	}
	switch {
	case m.Schema != manifestSchema:
		return m, fmt.Errorf("unsupported schema %d (want %d)", m.Schema, manifestSchema)
	case !idRE.MatchString(m.ID):
		return m, fmt.Errorf("invalid id %q", m.ID)
	case m.HealthURL != "" && safeURL(m.HealthURL) == "":
		return m, errors.New("healthUrl must be http(s)")
	case m.Unit != "" && !unitRE.MatchString(m.Unit):
		return m, fmt.Errorf("unit must look like user:name.service or system:name.service, not %q", m.Unit)
	case m.Container != "" && !containerNameRE.MatchString(m.Container):
		return m, fmt.Errorf("invalid container %q", m.Container)
	case m.Role != "" && m.Role != "metrics" && m.Role != "logs":
		return m, fmt.Errorf("role must be metrics or logs, not %q", m.Role)
	case m.Parent != "" && !idRE.MatchString(m.Parent):
		return m, fmt.Errorf("invalid parent %q", m.Parent)
	}
	if m.Stats != nil {
		if err := m.Stats.check(); err != nil {
			return m, fmt.Errorf("stats: %w", err)
		}
	}
	return m, nil
}

// isLoopback reports whether a health URL points at the host itself, which the
// container can't reach: the host timer checks those.
func isLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// hostFacts is what the host timer writes: per manifest id, the unit's
// systemctl is-active answer and the loopback health check's HTTP status.
type hostFacts struct {
	GeneratedAt time.Time           `json:"generatedAt"`
	Services    map[string]hostFact `json:"services"`
}
type hostFact struct {
	Unit  string `json:"unit"`
	HTTP  int    `json:"http"`
	Error string `json:"error"`
	// What a running unit uses; CPU is % of one CPU over the last minute.
	Memory     uint64  `json:"memory"`
	MemoryMax  uint64  `json:"memoryMax"` // 0: no limit
	CPUPercent float64 `json:"cpuPercent"`
	Tasks      uint64  `json:"tasks"`
	Restarts   int     `json:"restarts"`
	Since      string  `json:"since"`      // when it started
	LastRun    string  `json:"lastRun"`    // timers: when its job last ran…
	LastResult string  `json:"lastResult"` // …and systemd's result, "success" when it went well
	Size       uint64  `json:"size"`       // bytes in the manifest's path
}

func readFacts(path string) *hostFacts {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f hostFacts
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return &f
}

// serverService is one row of Dev and its Gatus check.
type serverService struct {
	ID, Label, Group, Description, URL, Icon string

	Container string // container name, when it runs in one
	State     string // Docker's state: running, exited…
	Health    string // Docker's health: healthy, unhealthy, starting or ""
	Unit      string
	HealthURL string

	Check  string // what Gatus measures: "HTTP", "container", "host" or "" for none
	Alert  bool
	Paused bool // stopped from the dashboard
	DNS    *dnsCheck

	// For its card (apps.go).
	Name, Parent, Version string
	App                   string   // the whole app's name, on its main container
	Project, Compose      string   // Compose project and service
	DependsOn             []string // Compose services it starts after
	Image, ImageID        string
	Manifest              bool // a manifest describes it
}
type dnsCheck struct{ Server, Name string }

type discoveredContainer struct {
	dockerContainer
	restart string // restart policy: no, always, unless-stopped, on-failure
}

func (c discoveredContainer) service() string { return c.Labels["com.docker.compose.service"] }

// health is Docker's health from the list's Status, e.g. "Up 2 hours (healthy)".
func (c discoveredContainer) health() string {
	switch {
	case strings.Contains(c.Status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(c.Status, "(health: starting)"):
		return "starting"
	case strings.Contains(c.Status, "(healthy)"):
		return "healthy"
	}
	return ""
}

// alwaysOn: Docker brings it back by itself, so it is meant to be running.
func (c discoveredContainer) alwaysOn() bool {
	return c.restart == "always" || c.restart == "unless-stopped"
}

func serverName() string { return envOr("SERVER_NAME", "This server") }

// internetCheck is INTERNET_CHECK, "server name" (default "1.1.1.1 example.com");
// blank turns it off.
func internetCheck() *dnsCheck {
	fields := strings.Fields(configured("INTERNET_CHECK", "1.1.1.1 example.com"))
	if len(fields) != 2 {
		return nil
	}
	return &dnsCheck{Server: fields[0], Name: fields[1]}
}

// buildServer merges containers and manifests into rows. stopped holds the
// check ids of containers stopped from the dashboard.
func buildServer(containers []discoveredContainer, manifests []serviceManifest, stopped map[string]bool, dns *dnsCheck) []serverService {
	group := serverName()
	used := map[int]bool{} // manifests already matched to a container
	projects := projectManifests(containers, manifests)
	var rows []serverService
	for _, c := range containers {
		name := c.name()
		ids := checkIDs(name, c.Labels)
		match := -1
		for i, m := range manifests {
			if used[i] {
				continue
			}
			if projects[name] == i+1 || (m.Container != "" && (m.Container == name || m.Container == c.service())) || (m.Container == "" && containsFold(ids, m.ID)) {
				match = i
				break
			}
		}
		paused := false
		for _, id := range ids {
			paused = paused || stopped[id]
		}
		if !(isRunning(c.State) || c.alwaysOn() || c.restart == "on-failure" || paused || match >= 0 || c.Labels[controlLabel] == "true") {
			continue // a finished one-off job
		}
		label := c.service()
		if label == "" {
			label = name
		}
		s := serverService{ID: label, Label: label, Group: group, Container: name, State: c.State, Health: c.health(), Paused: paused,
			URL: safeURL(c.Labels[urlLabel]), HealthURL: safeURL(c.Labels[healthLabel]), Alert: c.alwaysOn(), Description: shortImage(c.Image),
			Name: strings.TrimSpace(c.Labels[nameLabel]), App: strings.TrimSpace(c.Labels[appLabel]), Parent: strings.TrimSpace(c.Labels[parentLabel]), Icon: strings.TrimSpace(c.Labels[iconLabel]),
			Project: c.Labels["com.docker.compose.project"], Compose: c.service(), DependsOn: dependsOn(c.Labels), Image: c.Image, ImageID: c.ImageID}
		if g := strings.TrimSpace(c.Labels[groupLabel]); g != "" {
			s.Group = g
		}
		switch c.Labels[alertLabel] {
		case "true":
			s.Alert = true
		case "false":
			s.Alert = false
		}
		if match >= 0 {
			used[match] = true
			s.merge(manifests[match])
		}
		rows = append(rows, s)
	}
	for i, m := range manifests {
		if used[i] {
			continue
		}
		s := serverService{ID: m.ID, Label: m.ID, Group: group, Paused: stopped[m.ID], Alert: m.Unit != "" || m.HealthURL != ""}
		s.merge(m)
		if m.Container != "" && s.Unit == "" && s.HealthURL == "" {
			// Its container isn't there: not created yet, or removed.
			s.Description = "No container named " + m.Container
		}
		rows = append(rows, s)
	}
	if dns != nil {
		rows = append(rows, serverService{ID: "internet", Label: "internet", Group: group, Icon: "mdi:web", DNS: dns, Alert: true,
			Description: "DNS " + dns.Name + " via " + dns.Server})
	}
	seen := map[string]bool{}
	out := rows[:0]
	for _, s := range rows {
		key := strings.ToLower(s.Group + "\x00" + s.ID)
		if seen[key] && s.Container != "" && s.Container != s.ID {
			s.ID, s.Label = s.Container, s.Container // two Compose projects with a "db" service
			key = strings.ToLower(s.Group + "\x00" + s.ID)
		}
		if seen[key] {
			log.Printf("server discovery: skipping a second %q in %s", s.ID, s.Group)
			continue
		}
		seen[key] = true
		s.decide()
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Label) < strings.ToLower(out[j].Label) })
	return out
}

// projectManifests finds the manifests that name a whole Compose project, as an
// installer does for an app of several containers: it describes the project's
// main container. Values are the manifest's index plus one.
func projectManifests(containers []discoveredContainer, manifests []serviceManifest) map[string]int {
	out := map[string]int{}
	for i, m := range manifests {
		best, rank := "", 100
		for _, c := range containers {
			if m.Container == "" || m.Container == c.name() || m.Container == c.service() {
				best = ""
				break // it names one container
			}
			if c.Labels["com.docker.compose.project"] != m.Container || c.Labels[controlLabel] == "false" {
				continue
			}
			for n, name := range mainNames {
				if c.service() == name && n < rank {
					best, rank = c.name(), n
				}
			}
		}
		if best != "" && out[best] == 0 {
			out[best] = i + 1
		}
	}
	return out
}

// dependsOn reads Compose's own label, "db:service_healthy:false,redis:…".
func dependsOn(labels map[string]string) []string {
	var out []string
	for _, item := range splitList(labels["com.docker.compose.depends_on"]) {
		name, _, _ := strings.Cut(item, ":")
		out = append(out, name)
	}
	return out
}

func (s *serverService) merge(m serviceManifest) {
	s.ID, s.Label, s.Manifest = m.ID, m.ID, true
	if m.Name != "" {
		s.Name = m.Name
	}
	if m.Parent != "" {
		s.Parent = m.Parent
	}
	s.Version = m.Version
	if m.Description != "" {
		s.Description = m.Description
	}
	if m.Group != "" {
		s.Group = m.Group
	}
	if u := safeURL(m.URL); u != "" {
		s.URL = u
	}
	if m.HealthURL != "" {
		s.HealthURL = m.HealthURL
	}
	if m.Icon != "" {
		s.Icon = m.Icon
	}
	s.Unit = m.Unit
	if m.Alert != nil {
		s.Alert = *m.Alert
	}
}

// decide picks the row's one check.
func (s *serverService) decide() {
	switch {
	case s.DNS != nil:
		s.Check = "DNS"
	case s.Paused:
		s.Check, s.Description = "", "Stopped from the dashboard · checks resume when it starts"
	case s.Container != "" && !isRunning(s.State) && !s.Alert:
		s.Check, s.Description = "", "Stopped · started when needed, so no alerts"
	case s.HealthURL != "" && !isLoopback(s.HealthURL):
		s.Check = "HTTP"
	case s.Unit != "" || s.HealthURL != "":
		s.Check = "host"
	case s.Container != "":
		s.Check = "container"
	}
}

// checkLabel is how the row's check is described on the page.
func (s serverService) checkLabel() string {
	switch s.Check {
	case "container":
		return "container"
	case "host":
		if s.Unit != "" {
			return "service"
		}
		return "HTTP"
	}
	return s.Check
}

func probeBase() string { return "http://" + envOr("BRIDGE_ADDR", "127.0.0.1:7801") }

// serverEndpoints turns rows into Gatus checks: direct HTTP every 2 minutes,
// container and host probes every minute, DNS every 5. Rows that aren't
// expected to run all the time are checked without alerts.
func serverEndpoints(rows []serverService) []map[string]any {
	alerts := gatusAlerts(configured("SERVER_ALERT_TYPE", "telegram"))
	endpoints := []map[string]any{}
	for _, s := range rows {
		e := map[string]any{"name": s.ID, "group": s.Group, "conditions": []string{"[STATUS] == 200"}, "alerts": []map[string]any{}}
		if s.Alert {
			e["alerts"] = alerts
		}
		switch s.Check {
		case "DNS":
			e["url"], e["interval"] = s.DNS.Server, "5m"
			e["dns"] = map[string]string{"query-name": s.DNS.Name, "query-type": "A"}
			e["conditions"] = []string{"[DNS_RCODE] == NOERROR"}
		case "HTTP":
			e["url"], e["interval"] = strings.ReplaceAll(s.HealthURL, "$", "$$"), "2m"
		case "container":
			e["url"], e["interval"] = probeBase()+"/probe/container/"+url.PathEscape(s.Container), "1m"
		case "host":
			e["url"], e["interval"] = probeBase()+"/probe/host/"+url.PathEscape(s.ID), "1m"
		default:
			continue
		}
		endpoints = append(endpoints, e)
	}
	return endpoints
}

// writeServerChecks replaces only the generator's own file, and only when its
// content changes, so Gatus reloads once per real change. Other *.yml files
// in the directory are never touched.
func writeServerChecks(path string, rows []serverService) (bool, error) {
	body, err := json.MarshalIndent(map[string]any{"endpoints": serverEndpoints(rows)}, "", "  ")
	if err != nil {
		return false, err
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, body) {
		return false, nil
	}
	// Gatus loads only *.yml/*.yaml, so it never reads the half-written temporary file.
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, body, 0600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// ── Current state, shared with the page, probes and container control ───

type serverSnapshot struct {
	Services     []serverService
	Manifests    []serviceManifest
	Facts        *hostFacts
	Containers   map[string]discoveredContainer // by name
	ContainersAt time.Time                      // zero without container control
}

var (
	serverMu    sync.RWMutex
	server      *serverSnapshot
	serverEvery = 30 * time.Second // swapped in tests
	serverKick  = make(chan struct{}, 1)
)

// kickServer asks the watcher to look again now, e.g. after a container was
// stopped or started from the dashboard.
func kickServer() {
	select {
	case serverKick <- struct{}{}:
	default:
	}
}

func currentServer() *serverSnapshot {
	serverMu.RLock()
	defer serverMu.RUnlock()
	return server
}
func setServer(s *serverSnapshot) {
	serverMu.Lock()
	server = s
	serverMu.Unlock()
}

// serverEnabled: Dragonfly runs on a server it can look at.
func serverEnabled() bool { return os.Getenv("SERVICES_DIR") != "" || control != nil }

type serverWatcher struct {
	dir, facts, output string // output "" keeps the rows for the page without writing checks
	restart            map[string]string
	containers         []discoveredContainer
	containersAt       time.Time
	problems           string
}

func newServerWatcher(output string) *serverWatcher {
	return &serverWatcher{dir: os.Getenv("SERVICES_DIR"), facts: os.Getenv("FACTS_FILE"), output: output, restart: map[string]string{}}
}

// listContainers refreshes the container list, keeping the last one when the
// socket proxy doesn't answer, and inspects new containers once for their
// restart policy.
func (w *serverWatcher) listContainers(ctx context.Context) {
	if control == nil {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	list, err := control.docker.list(listCtx)
	cancel()
	if err != nil {
		log.Printf("server discovery: %v; keeping the last container list", err)
		return
	}
	alive := map[string]bool{}
	out := make([]discoveredContainer, 0, len(list))
	for _, c := range list {
		alive[c.ID] = true
		policy, ok := w.restart[c.ID]
		if !ok {
			inspectCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			info, err := control.docker.inspect(inspectCtx, c.ID)
			cancel()
			if err == nil {
				policy = info.HostConfig.RestartPolicy.Name
				w.restart[c.ID] = policy
			}
		}
		out = append(out, discoveredContainer{dockerContainer: c, restart: policy})
	}
	for id := range w.restart {
		if !alive[id] {
			delete(w.restart, id)
		}
	}
	w.containers, w.containersAt = out, time.Now()
}

func (w *serverWatcher) sync(ctx context.Context) {
	if !serverEnabled() {
		// Not on a server (the cloud copies): no rows, and no server.yml.
		setServer(nil)
		if w.output != "" {
			if err := os.Remove(w.output); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("server checks %s: %v", w.output, err)
			}
		}
		return
	}
	w.listContainers(ctx)
	manifests, problems := readManifests(w.dir)
	if text := strings.Join(problems, "\n"); text != w.problems {
		w.problems = text
		for _, p := range problems {
			log.Print(p)
		}
	}
	facts := readFacts(w.facts)
	reconcileNative(facts)
	rows := buildServer(w.containers, manifests, stoppedChecks(), internetCheck())
	byName := map[string]discoveredContainer{}
	for _, c := range w.containers {
		byName[c.name()] = c
	}
	setServer(&serverSnapshot{Services: rows, Manifests: manifests, Facts: facts, Containers: byName, ContainersAt: w.containersAt})
	w.write(rows)
}

func (w *serverWatcher) write(rows []serverService) {
	if w.output == "" {
		return
	}
	changed, err := writeServerChecks(w.output, rows)
	if err != nil {
		log.Printf("server checks %s: %v", w.output, err)
		return
	}
	if changed && rows != nil {
		checks, paused := 0, 0
		for _, s := range rows {
			if s.Check != "" {
				checks++
			}
			if s.Paused {
				paused++
			}
		}
		extra := ""
		if paused > 0 {
			extra = fmt.Sprintf(" (%d paused: stopped from the dashboard)", paused)
		}
		log.Printf("server checks updated: %d services, %d checks%s", len(rows), checks, extra)
	}
}

func (w *serverWatcher) run(stop <-chan struct{}) {
	t := time.NewTicker(serverEvery)
	defer t.Stop()
	for {
		w.sync(context.Background())
		select {
		case <-stop:
			return
		case <-t.C:
		case <-serverKick:
		}
	}
}

// ── Probes: what Gatus checks for containers and host services ──────

// handleProbe answers on the private bridge port: 200 while the container or
// host service is up, 503 (or 404) with the reason otherwise.
func handleProbe(w http.ResponseWriter, r *http.Request) {
	snap := currentServer()
	kind, name := r.PathValue("kind"), r.PathValue("name")
	fail := func(status int, format string, args ...any) {
		http.Error(w, fmt.Sprintf(format, args...), status)
	}
	if snap == nil {
		fail(http.StatusServiceUnavailable, "server discovery is off")
		return
	}
	switch kind {
	case "container":
		if snap.ContainersAt.IsZero() || time.Since(snap.ContainersAt) > containersMaxAge {
			fail(http.StatusServiceUnavailable, "the Docker socket proxy isn't answering")
			return
		}
		c, ok := snap.Containers[name]
		switch {
		case !ok:
			fail(http.StatusNotFound, "no container named %s", name)
		case !isRunning(c.State) || c.State == "restarting":
			fail(http.StatusServiceUnavailable, "%s is %s", name, c.State)
		case c.health() == "unhealthy":
			fail(http.StatusServiceUnavailable, "%s is unhealthy", name)
		default:
			w.Write([]byte(c.State + " " + c.health()))
		}
	case "host":
		var row *serverService
		for i := range snap.Services {
			if snap.Services[i].ID == name && snap.Services[i].Check == "host" {
				row = &snap.Services[i]
			}
		}
		if row == nil {
			fail(http.StatusNotFound, "no host service named %s", name)
			return
		}
		if snap.Facts == nil || time.Since(snap.Facts.GeneratedAt) > factsMaxAge {
			fail(http.StatusServiceUnavailable, "no recent host facts: is dragonfly-facts.timer running on the host?")
			return
		}
		f, ok := snap.Facts.Services[name]
		switch {
		case !ok:
			fail(http.StatusServiceUnavailable, "the host timer hasn't checked %s yet", name)
		case row.Unit != "" && f.Unit != "active":
			fail(http.StatusServiceUnavailable, "%s is %s", row.Unit, orDefault(f.Unit, "unknown"))
		case row.HealthURL != "" && f.HTTP != http.StatusOK:
			fail(http.StatusServiceUnavailable, "health check answered %d %s", f.HTTP, f.Error)
		default:
			w.Write([]byte("ok"))
		}
	default:
		http.NotFound(w, r)
	}
}

// shortImage drops the digest: "postgres:17@sha256:…" is shown as "postgres:17".
func shortImage(image string) string {
	image, _, _ = strings.Cut(image, "@")
	return image
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(s, v) {
			return true
		}
	}
	return false
}

// ── Dev tab ────────────────────────────────────────────────────────

// loadOthers lists every Gatus check that is neither Live nor Staging: the
// server's services (including those without a check) and any extra checks
// the user added, grouped by their Gatus group, A to Z within each.
func loadOthers(gatus []gatusStatus, snap *serverSnapshot) deploymentEnvironment {
	env := deploymentEnvironment{ID: "others", Label: "Dev", Services: []deploymentStatus{}, Groups: []deploymentGroup{}}
	owned := map[string]bool{}
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			owned[d.GatusGroup] = true
		}
	}
	find := func(group, name string) *gatusStatus {
		for i := range gatus {
			if gatus[i].Group == group && gatus[i].Name == name {
				return &gatus[i]
			}
		}
		return nil
	}
	used := map[string]bool{}
	// check names the measurement ("HTTP", "DNS"…); empty means there is none.
	row := func(group, name, label, description, open, icon, check string) deploymentStatus {
		key := gatusEndpointKey(group, name)
		s := deploymentStatus{Kind: "check", Environment: env.ID, Group: group, Dependencies: []serviceStatus{}, serviceStatus: serviceStatus{Name: key, Label: label, IconURL: iconURL(icon), SignIn: open, StatusLabel: "Status", State: "unknown", MeasurementSource: "none", Description: description}}
		if check == "" {
			return s
		}
		s.MeasurementSource = "gatus"
		s.GatusURL = gatusEndpointURL(key)
		if endpoint := find(group, name); endpoint != nil {
			used[group+"\x00"+name] = true
			if endpoint.Key != "" {
				s.GatusURL = gatusEndpointURL(endpoint.Key)
			}
			applyGatusResult(&s.serviceStatus, *endpoint, check)
			s.Checks = endpoint.checks()
			if s.MeasuredAt != nil && s.Fresh && description != "" {
				s.Description = description + " · " + s.Description
			}
		}
		s.Status = s.GatusURL
		return s
	}
	serverGroups := map[string]bool{}
	if snap != nil {
		for _, svc := range snap.Services {
			serverGroups[svc.Group] = true
			r := row(svc.Group, svc.ID, svc.Label, svc.Description, svc.URL, "", svc.checkLabel())
			r.container, r.serviceID, r.unit = svc.Container, svc.ID, svc.Unit
			r.service = &svc
			env.Services = append(env.Services, r)
		}
	}
	for _, endpoint := range gatus {
		if owned[endpoint.Group] || used[endpoint.Group+"\x00"+endpoint.Name] {
			continue
		}
		description := "Extra Gatus check"
		if serverGroups[endpoint.Group] {
			description = "No longer found on this server"
		}
		env.Services = append(env.Services, row(endpoint.Group, endpoint.Name, endpoint.Name, description, "", "mdi:check-network-outline", "Gatus"))
	}
	sort.SliceStable(env.Services, func(i, j int) bool {
		return strings.ToLower(env.Services[i].Label) < strings.ToLower(env.Services[j].Label)
	})
	seen := map[string]bool{}
	labels := []string{}
	for _, s := range env.Services {
		if !seen[s.Group] {
			seen[s.Group] = true
			labels = append(labels, s.Group)
		}
	}
	primary := serverName()
	rank := func(label string) int {
		switch {
		case label == primary:
			return 0
		case serverGroups[label]:
			return 1
		}
		return 2
	}
	sort.SliceStable(labels, func(i, j int) bool {
		if rank(labels[i]) != rank(labels[j]) {
			return rank(labels[i]) < rank(labels[j])
		}
		return rank(labels[i]) != 0 && labels[i] < labels[j]
	})
	for _, label := range labels {
		env.Groups = append(env.Groups, deploymentGroup{Label: label})
	}
	return env
}
