package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// documentedAllowlist reads the socket-proxy allowlist from the home lab
// compose.yml, so the fake Docker API refuses exactly what the real proxy would.
func documentedAllowlist(t *testing.T) map[string]*regexp.Regexp {
	t.Helper()
	raw, err := os.ReadFile("../deploy/homelab/compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	rules := map[string]*regexp.Regexp{}
	for _, m := range regexp.MustCompile(`'-allow(GET|POST|HEAD|PUT|DELETE)=([^']+)'`).FindAllStringSubmatch(string(raw), -1) {
		rules[m[1]] = regexp.MustCompile("^" + m[2] + "$") // socket-proxy anchors every rule
	}
	if rules["GET"] == nil || rules["POST"] == nil || len(rules) != 2 {
		t.Fatalf("compose.yml must give exactly an -allowGET and an -allowPOST rule: %v", rules)
	}
	return rules
}

type fakeContainer struct {
	id, name, image, state string
	labels                 map[string]string
	memory, nanoCPUs       int64
	memUsed                uint64
	cpuDelta               uint64
}

type fakeDocker struct {
	t          *testing.T
	mu         sync.Mutex
	containers []*fakeContainer
	requests   []string // "METHOD path"
	failStop   bool
}

func newFakeDocker(t *testing.T) (*fakeDocker, *httptest.Server) {
	allow := documentedAllowlist(t)
	f := &fakeDocker{t: t, containers: []*fakeContainer{
		{id: "aaaaaaaaaaaa1111", name: "immich", image: "ghcr.io/immich-app/immich-server", state: "running", memory: 512 << 20, nanoCPUs: 1e9, memUsed: 100 << 20, cpuDelta: 50,
			labels: map[string]string{controlLabel: "true", urlLabel: "https://beszel.example.ts.net:8090"}},
		{id: "bbbbbbbbbbbb2222", name: "jellyfin", image: "jellyfin/jellyfin", state: "running", memUsed: 900 << 20, cpuDelta: 200,
			labels: map[string]string{controlLabel: "true", urlLabel: "javascript:alert(1)", "com.docker.compose.service": "media", checkLabel: "jellyfin,media-check"}},
		{id: "cccccccccccc3333", name: "diun", image: "crazymax/diun", state: "exited",
			labels: map[string]string{controlLabel: "true"}},
		// Opted out: never shown or controlled.
		{id: "dddddddddddd4444", name: "notes", image: "example/notes", state: "running", memUsed: 2 << 30,
			labels: map[string]string{controlLabel: "false"}},
		// Unlabelled: tracked and controllable without any label.
		{id: "eeeeeeeeeeee5555", name: "imgproxy-imgproxy-1", image: "ghcr.io/imgproxy/imgproxy:v4", state: "running", memUsed: 50 << 20, cpuDelta: 10,
			labels: map[string]string{"com.docker.compose.service": "imgproxy"}},
		// Protected by image: shown, never controlled.
		{id: "ffffffffffff6666", name: "dns", image: "adguard/adguardhome:latest", state: "running", memUsed: 30 << 20, cpuDelta: 10},
		// A finished one-off job: stopped and unlabelled, so left out.
		{id: "999999999999aaaa", name: "app-migrations-1", image: "example/migrate", state: "exited"},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		if rule := allow[r.Method]; rule == nil || !rule.MatchString(r.URL.Path) {
			t.Errorf("the socket proxy would refuse %s %s", r.Method, r.URL.Path)
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, dockerAPIVersion)
		parts := strings.Split(strings.Trim(path, "/"), "/")
		switch {
		case path == "/containers/json":
			if r.URL.Query().Get("all") != "true" {
				t.Errorf("list must ask for stopped containers too: %s", r.URL.RawQuery)
			}
			out := []map[string]any{}
			for _, c := range f.containers {
				out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Image": c.image, "State": c.state, "Status": c.state, "Labels": c.labels})
			}
			json.NewEncoder(w).Encode(out)
		case len(parts) == 3 && parts[0] == "containers":
			c := f.find(parts[1])
			if c == nil {
				http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
				return
			}
			switch parts[2] {
			case "json":
				json.NewEncoder(w).Encode(map[string]any{"Id": c.id, "Name": "/" + c.name, "State": map[string]any{"Status": c.state, "Running": c.state == "running"},
					"Config": map[string]any{"Image": c.image, "Labels": c.labels}, "HostConfig": map[string]any{"Memory": c.memory, "NanoCpus": c.nanoCPUs}})
			case "stats":
				if r.URL.Query().Get("stream") != "false" {
					t.Error("stats must not stream")
				}
				json.NewEncoder(w).Encode(map[string]any{
					"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 1000 + c.cpuDelta}, "system_cpu_usage": 2000, "online_cpus": 4},
					"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 1000}, "system_cpu_usage": 1000, "online_cpus": 4},
					"memory_stats": map[string]any{"usage": c.memUsed + 10<<20, "limit": 8 << 30, "stats": map[string]any{"inactive_file": 10 << 20}},
				})
			case "start", "restart":
				if c.id != parts[1] {
					t.Errorf("actions must address the inspected id, got %s", parts[1])
				}
				if parts[2] == "start" && c.state == "running" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				c.state = "running"
				w.WriteHeader(http.StatusNoContent)
			case "stop":
				if c.id != parts[1] {
					t.Errorf("actions must address the inspected id, got %s", parts[1])
				}
				if f.failStop {
					http.Error(w, `{"message":"cannot stop container: permission denied"}`, http.StatusInternalServerError)
					return
				}
				c.state = "exited"
				w.WriteHeader(http.StatusNoContent)
			}
		case path == "/system/df":
			json.NewEncoder(w).Encode(map[string]any{
				"LayersSize": 3 << 30,
				"Images": []map[string]any{
					{"RepoTags": []string{"henrygd/beszel:latest"}, "Size": 1 << 30, "SharedSize": 0, "Containers": 1},
					{"RepoTags": []string{}, "Size": 300 << 20, "SharedSize": 100 << 20, "Containers": 0},
				},
				"BuildCache": []map[string]any{{"Size": 1 << 30, "InUse": false, "Shared": false}, {"Size": 512 << 20, "InUse": true}},
			})
		case path == "/build/prune":
			json.NewEncoder(w).Encode(map[string]any{"CachesDeleted": []string{"x"}, "SpaceReclaimed": 1 << 30})
		case path == "/images/prune":
			if !strings.Contains(r.URL.Query().Get("filters"), "dangling") {
				t.Error("image prune must only remove dangling images")
			}
			json.NewEncoder(w).Encode(map[string]any{"SpaceReclaimed": 200 << 20})
		case path == "/_ping":
			w.Write([]byte("OK"))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return f, server
}

// find resolves a name or id prefix, as Docker does.
func (f *fakeDocker) find(ref string) *fakeContainer {
	for _, c := range f.containers {
		if c.name == ref || strings.HasPrefix(c.id, ref) {
			return c
		}
	}
	return nil
}

func (f *fakeDocker) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if strings.HasPrefix(r, "POST ") {
			out = append(out, r)
		}
	}
	return out
}

func newTestControl(t *testing.T, dockerURL string) (*containerControl, *int) {
	t.Helper()
	t.Setenv("PUBLIC_URL", "https://dash.example.ts.net:8882")
	t.Setenv("BESZEL_URL", "https://beszel.example.ts.net:8090/")
	t.Setenv("DOZZLE_URL", "https://dozzle.example.ts.net")
	t.Setenv("CONTROL_STATE_FILE", filepath.Join(t.TempDir(), "state", "stopped.json"))
	ctl, err := newContainerControl(dockerURL)
	if err != nil {
		t.Fatal(err)
	}
	kicks := 0
	ctl.changed = func() { kicks++ }
	old := control
	control = ctl
	t.Cleanup(func() { control = old })
	return ctl, &kicks
}

func TestNewDockerClientValidatesURL(t *testing.T) {
	for _, raw := range []string{"tcp://socket-proxy:2375", "http://socket-proxy:2375/", "https://proxy.internal"} {
		if _, err := newDockerClient(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{"unix:///var/run/docker.sock", "/var/run/docker.sock", "socket-proxy:2375", "ftp://x"} {
		if _, err := newDockerClient(raw); err == nil {
			t.Errorf("%s accepted", raw)
		}
	}
}

func TestContainerSnapshotFiltersAndSorts(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	w := httptest.NewRecorder()
	handleContainers(w, httptest.NewRequest("GET", "/containers", nil))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	var resp containersResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range resp.Containers {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "jellyfin,immich,imgproxy-imgproxy-1,dns,diun" {
		t.Fatalf("every running container by RAM, then labelled stopped ones: %v", names)
	}
	for _, c := range resp.Containers {
		if c.Protected != (c.Name == "dns") {
			t.Fatalf("only AdGuard is protected: %+v", c)
		}
	}
	jelly, immich, diun := resp.Containers[0], resp.Containers[1], resp.Containers[4]
	if !immich.Measured || immich.MemUsed != 100<<20 || immich.MemLimit != 512<<20 || immich.MemBar != 20 || immich.MemText != "100 MiB of 512 MiB" {
		t.Fatalf("memory less page cache, against the limit: %+v", immich)
	}
	// 50/1000 of the system across 4 CPUs is 20% of one CPU; limited to one CPU.
	if immich.CPUPercent != 20 || immich.CPUBar != 20 || immich.CPUText != "20.0% of 1 CPU" {
		t.Fatalf("cpu: %+v", immich)
	}
	if immich.URL != "https://beszel.example.ts.net:8090" || immich.LogsURL != "https://dozzle.example.ts.net/container/aaaaaaaaaaaa" {
		t.Fatalf("links: %+v", immich)
	}
	if jelly.URL != "" || !jelly.Unlimited || jelly.MemText != "900 MiB · no limit" || jelly.MemBar != 11 || jelly.CPUBar != 20 || jelly.CPUText != "80.0% · no limit" {
		t.Fatalf("unsafe link dropped, unlimited container measured against the host: %+v", jelly)
	}
	if diun.Running || diun.Measured || diun.StoppedByYou || diun.MemBar != 0 {
		t.Fatalf("stopped container: %+v", diun)
	}
	if resp.MetricsURL != "https://beszel.example.ts.net:8090" || resp.Flash != nil {
		t.Fatalf("response: %+v", resp)
	}
	if resp.Disk.MeasuredAt == nil || resp.Disk.ImagesText != "3.0 GiB" || resp.Disk.Dangling != 1 || resp.Disk.DanglingText != "200 MiB" ||
		resp.Disk.BuildCacheText != "1.5 GiB" || resp.Disk.ReclaimableText != "1.2 GiB" {
		t.Fatalf("disk usage: %+v", resp.Disk)
	}
	if len(ctl.samples) != 4 {
		t.Fatalf("only running containers are measured: %d", len(ctl.samples))
	}
}

func TestContainerSnapshotUnreachableProxy(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	newTestControl(t, server.URL)
	w := httptest.NewRecorder()
	handleContainers(w, httptest.NewRequest("GET", "/containers", nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "can't reach the Docker socket proxy") || strings.Contains(w.Body.String(), "127.0.0.1") {
		t.Fatal(w.Code, w.Body.String())
	}
}

// glanceStub accepts only the "session=valid" cookie, as Glance's /home does.
func glanceStub(t *testing.T) (*url.URL, *int) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/home" || r.Method != http.MethodGet {
			t.Errorf("session check must only read /home: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Cookie") != "session=valid" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		w.Write([]byte("page shell"))
	}))
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	return u, &calls
}

func post(gateway http.Handler, path, origin, cookie, referer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	if referer != "" {
		r.Header.Set("Referer", referer)
	}
	w := httptest.NewRecorder()
	gateway.ServeHTTP(w, r)
	return w
}

const testOrigin = "https://dash.example.ts.net:8882"

func TestControlRoutesOffWithoutProxy(t *testing.T) {
	old := control
	control = nil
	t.Cleanup(func() { control = old })
	glance, calls := glanceStub(t)
	gateway := newGateway(glance, glance, nil)
	for _, path := range []string{"/api/containers/immich/stop", "/api/disk/prune"} {
		if w := post(gateway, path, testOrigin, "session=valid", ""); w.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	handleContainers(w, httptest.NewRequest("GET", "/containers", nil))
	if w.Code != http.StatusNotFound {
		t.Fatal("bridge route must be off too:", w.Code)
	}
	if *calls != 0 {
		t.Fatal("an off feature must not even check the session")
	}
	if len(stoppedChecks()) != 0 {
		t.Fatal("no checks are paused while control is off")
	}
}

func TestControlRoutesRefuseBeforeActing(t *testing.T) {
	docker, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	glance, calls := glanceStub(t)
	gateway := newGateway(glance, glance, ctl)
	for _, tc := range []struct {
		name, path, origin, cookie string
		status                     int
		sessionChecked             bool
	}{
		{"missing origin", "/api/containers/immich/stop", "", "session=valid", 403, false},
		{"foreign origin", "/api/containers/immich/stop", "https://evil.example", "session=valid", 403, false},
		{"null origin", "/api/containers/immich/stop", "null", "session=valid", 403, false},
		{"lookalike origin", "/api/containers/immich/stop", testOrigin + ".evil.example", "session=valid", 403, false},
		{"prune foreign origin", "/api/disk/prune", "https://evil.example", "session=valid", 403, false},
		{"no session", "/api/containers/immich/stop", testOrigin, "", 401, true},
		{"bad session", "/api/containers/immich/stop", testOrigin, "session=forged", 401, true},
		{"prune no session", "/api/disk/prune", testOrigin, "", 401, true},
		{"bad action", "/api/containers/immich/pause", testOrigin, "session=valid", 400, true},
		{"exec is not an action", "/api/containers/immich/exec", testOrigin, "session=valid", 400, true},
		{"bad name", "/api/containers/.hidden/stop", testOrigin, "session=valid", 400, true},
		{"opted out", "/api/containers/notes/stop", testOrigin, "session=valid", 403, true},
		{"protected", "/api/containers/dns/restart", testOrigin, "session=valid", 403, true},
		{"finished one-off job", "/api/containers/app-migrations-1/start", testOrigin, "session=valid", 403, true},
		{"id prefix of a labelled container", "/api/containers/aaaaaaaaaaaa/stop", testOrigin, "session=valid", 403, true},
		{"missing container", "/api/containers/ghost/start", testOrigin, "session=valid", 404, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := *calls
			w := post(gateway, tc.path, tc.origin, tc.cookie, testOrigin+"/muxaase")
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if checked := *calls > before; checked != tc.sessionChecked {
				t.Fatalf("session checked: %v", checked)
			}
		})
	}
	if posts := docker.posts(); len(posts) != 0 {
		t.Fatalf("nothing may reach Docker: %v", posts)
	}
	if len(ctl.state.read()) != 0 {
		t.Fatal("no marks for refused requests")
	}
}

func TestControlStopStartAndHomelabChecks(t *testing.T) {
	docker, server := newFakeDocker(t)
	ctl, kicks := newTestControl(t, server.URL)
	glance, _ := glanceStub(t)
	gateway := newGateway(glance, glance, ctl)
	inv, err := readHomelab("testdata/homelab.json")
	if err != nil {
		t.Fatal(err)
	}
	inv.Services = append(inv.Services, homelabService{ID: "jellyfin", HealthURL: "http://jellyfin:8096/health"}, homelabService{ID: "media-check", HealthURL: "http://media:1/"})
	checks := func() string {
		var names []string
		for _, e := range homelabEndpoints(inv) {
			names = append(names, e["name"].(string))
		}
		return strings.Join(names, ",")
	}
	if got := checks(); got != "beszel,jellyfin,media-check,internet" {
		t.Fatalf("before: %s", got)
	}

	w := post(gateway, "/api/containers/jellyfin/stop", testOrigin, "session=valid", testOrigin+"/muxaase?tab=others#top")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/muxaase" {
		t.Fatalf("redirect back to the page: %d %q", w.Code, w.Header().Get("Location"))
	}
	if posts := docker.posts(); len(posts) != 1 || posts[0] != "POST "+dockerAPIVersion+"/containers/bbbbbbbbbbbb2222/stop" {
		t.Fatalf("stop by id: %v", posts)
	}
	if m, ok := ctl.state.read()["jellyfin"]; !ok || strings.Join(m.Checks, ",") != "jellyfin,media-check" || *kicks == 0 {
		t.Fatalf("mark with the label's check ids, and rewrite homelab.yml: %+v %d", m, *kicks)
	}
	if got := checks(); got != "beszel,internet" {
		t.Fatalf("stopped app's checks leave homelab.yml: %s", got)
	}
	others := loadOthers(nil, inv)
	for _, s := range others.Services {
		if s.Label == "jellyfin" && (s.MeasurementSource != "none" || !strings.Contains(s.Description, "Stopped from the dashboard")) {
			t.Fatalf("Others row: %+v", s)
		}
	}
	resp, err := ctl.snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Flash == nil || !resp.Flash.OK || !strings.Contains(resp.Flash.Message, "jellyfin stopped") {
		t.Fatalf("flash: %+v", resp.Flash)
	}
	for _, c := range resp.Containers {
		if c.Name == "jellyfin" && (!c.StoppedByYou || c.Running) {
			t.Fatalf("stopped by you: %+v", c)
		}
	}

	// A plain foreign referer still lands on the dashboard.
	w = post(gateway, "/api/containers/jellyfin/start", testOrigin, "session=valid", "https://evil.example/phish")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/muxaase" {
		t.Fatalf("start: %d %q", w.Code, w.Header().Get("Location"))
	}
	if len(ctl.state.read()) != 0 || checks() != "beszel,jellyfin,media-check,internet" {
		t.Fatalf("starting clears the mark: %v %s", ctl.state.read(), checks())
	}

	// Restart of a running container, sent from another page.
	w = post(gateway, "/api/containers/immich/restart", testOrigin, "session=valid", testOrigin+"/home")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/home" {
		t.Fatalf("restart: %d %q", w.Code, w.Header().Get("Location"))
	}
	if posts := docker.posts(); posts[len(posts)-1] != "POST "+dockerAPIVersion+"/containers/aaaaaaaaaaaa1111/restart" {
		t.Fatalf("restart: %v", posts)
	}
}

func TestControlStopFailureKeepsChecks(t *testing.T) {
	docker, server := newFakeDocker(t)
	docker.failStop = true
	ctl, _ := newTestControl(t, server.URL)
	glance, _ := glanceStub(t)
	gateway := newGateway(glance, glance, ctl)
	w := post(gateway, "/api/containers/immich/stop", testOrigin, "session=valid", testOrigin+"/muxaase")
	if w.Code != http.StatusSeeOther {
		t.Fatal(w.Code)
	}
	if len(ctl.state.read()) != 0 || len(stoppedChecks()) != 0 {
		t.Fatal("a failed stop must not silence the app's checks")
	}
	resp, _ := ctl.snapshot(t.Context())
	if resp.Flash == nil || resp.Flash.OK || !strings.Contains(resp.Flash.Message, "couldn't stop immich: Docker: cannot stop container") {
		t.Fatalf("failure flash: %+v", resp.Flash)
	}
}

func TestStoppedMarksPersistAndReconcile(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, kicks := newTestControl(t, server.URL)
	// A mark survives a restart of Dragonfly: it lives in CONTROL_STATE_FILE.
	if err := ctl.state.mark("diun", []string{"diun"}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := ctl.state.mark("immich", []string{"immich"}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := ctl.state.mark("jellyfin", []string{"jellyfin"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(ctl.state.path); info.Mode().Perm() != 0600 {
		t.Fatal("state file must be private")
	}
	again, _ := newContainerControl(server.URL)
	if len(again.state.read()) != 3 {
		t.Fatal("marks must be read back from the file")
	}
	// immich was started outside the dashboard an hour after its mark;
	// jellyfin's stop may still be in progress, so its fresh mark stays.
	ctl.snapshot(t.Context())
	marks := ctl.state.read()
	if _, ok := marks["immich"]; ok || *kicks == 0 {
		t.Fatalf("running container's old mark must clear: %v", marks)
	}
	if _, ok := marks["diun"]; !ok {
		t.Fatal("still-stopped container keeps its mark")
	}
	if _, ok := marks["jellyfin"]; !ok {
		t.Fatal("a fresh mark is kept during the grace period")
	}
	// A corrupt state file is ignored rather than trusted.
	os.WriteFile(ctl.state.path, []byte("{not json"), 0600)
	if len(stoppedChecks()) != 0 {
		t.Fatal("corrupt state must not pause checks")
	}
}

func TestDiskPruneReportsReclaimedBytes(t *testing.T) {
	docker, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	glance, _ := glanceStub(t)
	gateway := newGateway(glance, glance, ctl)
	ctl.snapshot(t.Context()) // measure once
	w := post(gateway, "/api/disk/prune", testOrigin, "session=valid", testOrigin+"/muxaase")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/muxaase" {
		t.Fatal(w.Code, w.Header().Get("Location"))
	}
	posts := docker.posts()
	if len(posts) != 2 || posts[0] != "POST "+dockerAPIVersion+"/build/prune" || posts[1] != "POST "+dockerAPIVersion+"/images/prune" {
		t.Fatalf("prune build cache, then dangling images: %v", posts)
	}
	if !ctl.diskAt.IsZero() {
		t.Fatal("disk totals must be measured again after a prune")
	}
	resp, _ := ctl.snapshot(t.Context())
	if resp.Flash == nil || !resp.Flash.OK || resp.Flash.Message != "Reclaimed 1.2 GiB · build cache 1.0 GiB, dangling images 200 MiB" {
		t.Fatalf("flash: %+v", resp.Flash)
	}
	ctl.flash.at = time.Now().Add(-time.Minute)
	if resp, _ := ctl.snapshot(t.Context()); resp.Flash != nil {
		t.Fatal("the flash expires")
	}
}

func TestReturnPath(t *testing.T) {
	ctl := &containerControl{origin: originOf(testOrigin)}
	for referer, want := range map[string]string{
		testOrigin + "/muxaase":            "/muxaase",
		testOrigin + "/services?x=1":       "/services",
		testOrigin + "/":                   "/",
		testOrigin + "//evil.example/x":    "/muxaase",
		testOrigin + "/api/disk/prune":     "/muxaase",
		"https://evil.example/muxaase":     "/muxaase",
		"http://dash.example.ts.net:8882/": "/muxaase", // scheme matters
		"":                                 "/muxaase",
	} {
		if got := ctl.returnPath(referer); got != want {
			t.Errorf("%q: %q, want %q", referer, got, want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 512 << 20: "512 MiB", 5 << 20: "5.0 MiB", 150 << 30: "150 GiB", 64 << 20: "64 MiB", -5: "0 B"} {
		if got := formatBytes(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
}

func TestKickRewritesHomelabChecks(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	ctl.changed = kickHomelab
	old := homelabEvery
	homelabEvery = time.Hour // only the kick may rewrite the file
	t.Cleanup(func() { homelabEvery = old; setHomelab(nil) })
	dir := t.TempDir()
	inventory, output := filepath.Join(dir, "monitoring.json"), filepath.Join(dir, homelabFile)
	os.WriteFile(inventory, []byte(`{"schema":1,"services":[{"id":"immich","healthUrl":"http://immich:2283/api/server/ping"}]}`), 0600)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { (&homelabWatcher{inventory: inventory, output: output}).run(stop); close(done) }()
	t.Cleanup(func() { close(stop); <-done })
	waitFor := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if raw, err := os.ReadFile(output); err == nil {
				var doc struct{ Endpoints []generatedEndpoint }
				if json.Unmarshal(raw, &doc) == nil && len(doc.Endpoints) == want {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("homelab.yml never had %d checks", want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(1)
	if _, err := ctl.act(t.Context(), "immich", "stop"); err != nil {
		t.Fatal(err)
	}
	waitFor(0)
	if _, err := ctl.act(t.Context(), "immich", "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(1)
}

func TestContainerLinksFallBackToInventory(t *testing.T) {
	inv := &homelabInventory{Services: []homelabService{
		{ID: "Beszel", URL: "https://beszel.lab.ts.net/"},
		{ID: "dozzle", URL: "https://dozzle.lab.ts.net"},
		{ID: "notes", URL: "https://notes.lab.ts.net"},
	}}
	c := &containerControl{}
	if b, d := c.links(nil); b != "" || d != "" {
		t.Fatalf("no settings, no inventory: %q %q", b, d)
	}
	if b, d := c.links(inv); b != "https://beszel.lab.ts.net" || d != "https://dozzle.lab.ts.net" {
		t.Fatalf("from inventory: %q %q", b, d)
	}
	c = &containerControl{beszel: "https://metrics.example", dozzle: "https://logs.example"}
	if b, d := c.links(inv); b != "https://metrics.example" || d != "https://logs.example" {
		t.Fatalf("settings must win: %q %q", b, d)
	}
	unsafe := &homelabInventory{Services: []homelabService{{ID: "dozzle", URL: "javascript:alert(1)"}}}
	if _, d := (&containerControl{}).links(unsafe); d != "" {
		t.Fatalf("unsafe url kept: %q", d)
	}
}

func TestUnlabelledContainerIsControllable(t *testing.T) {
	docker, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	if _, err := ctl.act(t.Context(), "imgproxy-imgproxy-1", "restart"); err != nil {
		t.Fatal(err)
	}
	if posts := docker.posts(); len(posts) != 1 || !strings.HasSuffix(posts[0], "/containers/eeeeeeeeeeee5555/restart") {
		t.Fatalf("restart by id: %v", posts)
	}
	// Stopped from the dashboard, it stays listed so it can be started again.
	if _, err := ctl.act(t.Context(), "imgproxy-imgproxy-1", "stop"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.act(t.Context(), "imgproxy-imgproxy-1", "start"); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedContainers(t *testing.T) {
	t.Setenv("CONTROL_PROTECT", "Vault, example/db")
	ctl, err := newContainerControl("http://socket-proxy:2375")
	if err != nil {
		t.Fatal(err)
	}
	ctl.selfID = "abcdefabcdef"
	for _, tc := range []struct {
		id, name, image string
		labels          map[string]string
		want            bool
	}{
		{"1", "tailscale-1", "ghcr.io/tailscale/tailscale:v1.80", nil, true},
		{"1", "proxy", "docker.io/wollomatic/socket-proxy:1", nil, true},
		{"1", "beszel-beszel-agent-1", "henrygd/beszel-agent:0.21", nil, true},
		{"1", "adguard-home-adguard-home-1", "sha256:0123", map[string]string{"com.docker.compose.service": "adguard-home"}, true},
		{"1", "dragonfly-homelab-dragonfly-1", "e6339847697d", map[string]string{"com.docker.compose.project": "dragonfly-homelab"}, true},
		{"abcdefabcdef99", "renamed", "whatever", nil, true},
		{"1", "dragonfly-local", "dragonfly:latest", nil, true},
		{"1", "cache", "docker.dragonflydb.io/dragonflydb/dragonfly", nil, false},
		{"1", "app", "example/app", map[string]string{controlLabel: "protect"}, true},
		{"1", "vault", "hashicorp/vault", nil, true},
		{"1", "pg", "registry.local:5000/example/db:16", nil, true},
		{"1", "imgproxy-imgproxy-1", "ghcr.io/imgproxy/imgproxy:v4", map[string]string{"com.docker.compose.service": "imgproxy"}, false},
		{"1", "beszel-notes", "example/beszel-notes", nil, false},
	} {
		if got := ctl.protected(tc.id, tc.name, tc.image, tc.labels); got != tc.want {
			t.Errorf("%s (%s): protected=%v, want %v", tc.name, tc.image, got, tc.want)
		}
	}
}

func TestImageRepo(t *testing.T) {
	for in, want := range map[string]string{
		"tailscale/tailscale":                    "tailscale/tailscale",
		"ghcr.io/tailscale/tailscale:v1.80":      "tailscale/tailscale",
		"localhost:5000/team/app:dev":            "team/app",
		"nginx":                                  "nginx",
		"docker.io/library/nginx:1.27@sha256:ab": "nginx",
		"Adguard/AdGuardHome:latest":             "adguard/adguardhome",
	} {
		if got := imageRepo(in); got != want {
			t.Errorf("imageRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAppURLFromLabelOrInventory(t *testing.T) {
	inv := &homelabInventory{Services: []homelabService{{ID: "imgproxy", URL: "https://lab.ts.net:8080"}, {ID: "bad", URL: "javascript:x"}}}
	if u := appURL("imgproxy-imgproxy-1", map[string]string{"com.docker.compose.service": "imgproxy"}, inv); u != "https://lab.ts.net:8080" {
		t.Fatalf("by Compose service: %q", u)
	}
	if u := appURL("x", map[string]string{urlLabel: "https://own.example"}, inv); u != "https://own.example" {
		t.Fatalf("label wins: %q", u)
	}
	if u := appURL("bad", nil, inv); u != "" {
		t.Fatalf("unsafe url: %q", u)
	}
}
