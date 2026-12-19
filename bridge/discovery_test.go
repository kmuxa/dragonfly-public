package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeManifest(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestReadManifests(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "a-beszel.json", `{"schema": 1, "id": "beszel", "url": "https://lab.example.ts.net:8090", "healthUrl": "http://beszel:8090/api/health", "role": "metrics", "futureField": {"ignored": true}}`)
	writeManifest(t, dir, "b-t3code.json", `{"schema": 1, "id": "t3code", "unit": "user:t3code.service", "healthUrl": "http://127.0.0.1:3773/"}`)
	writeManifest(t, dir, "notes.txt", `not a manifest`)
	for name, body := range map[string]string{
		"c-schema.json":    `{"schema": 2, "id": "x"}`,
		"c-missing.json":   `{"id": "x"}`,
		"c-broken.json":    `{"schema": 1,`,
		"c-dup.json":       `{"schema": 1, "id": "Beszel"}`,
		"c-empty-id.json":  `{"schema": 1, "id": ""}`,
		"c-bad-id.json":    `{"schema": 1, "id": "../etc"}`,
		"c-bad-url.json":   `{"schema": 1, "id": "x", "healthUrl": "file:///etc/passwd"}`,
		"c-bad-unit.json":  `{"schema": 1, "id": "x", "unit": "t3code.service; rm -rf /"}`,
		"c-bad-role.json":  `{"schema": 1, "id": "x", "role": "admin"}`,
		"c-bad-cname.json": `{"schema": 1, "id": "x", "container": "-x"}`,
	} {
		writeManifest(t, dir, name, body)
	}
	got, problems := readManifests(dir)
	if len(got) != 2 || got[0].ID != "beszel" || got[1].Unit != "user:t3code.service" {
		t.Fatalf("manifests: %+v", got)
	}
	if len(problems) != 10 {
		t.Fatalf("every bad file is reported, the good ones kept: %v", problems)
	}
	if got, problems := readManifests(filepath.Join(dir, "absent")); len(got) != 0 || len(problems) != 0 {
		t.Fatal("a missing folder means no manifests")
	}
}

func container(name, state, restart string, labels map[string]string) discoveredContainer {
	return discoveredContainer{dockerContainer: dockerContainer{ID: name + "-id", Names: []string{"/" + name}, Image: "example/" + name, State: state, Status: state, Labels: labels}, restart: restart}
}

func byID(rows []serverService) map[string]serverService {
	out := map[string]serverService{}
	for _, s := range rows {
		out[s.ID] = s
	}
	return out
}

func TestBuildServer(t *testing.T) {
	t.Setenv("SERVER_NAME", "envy")
	no, yes := false, true
	containers := []discoveredContainer{
		container("beszel-beszel-1", "running", "unless-stopped", map[string]string{"com.docker.compose.service": "beszel"}),
		container("diun-diun-1", "running", "always", map[string]string{"com.docker.compose.service": "diun", alertLabel: "false"}),
		container("redroid", "exited", "no", nil),              // on demand, stopped: listed, quiet
		container("scratch", "running", "no", nil),             // running, not always on: checked, quiet
		container("crashed", "exited", "unless-stopped", nil),  // meant to run: checked and alerting
		container("app-migrations-1", "exited", "no", nil),     // finished one-off job: left out
		container("jellyfin", "exited", "unless-stopped", nil), // stopped from the dashboard
		container("web-db-1", "running", "always", map[string]string{"com.docker.compose.service": "db"}),
		container("api-db-1", "running", "always", map[string]string{"com.docker.compose.service": "db"}),
		container("media", "running", "always", map[string]string{groupLabel: "Media", healthLabel: "http://media:80/health", urlLabel: "https://media.example"}),
	}
	manifests := []serviceManifest{
		{Schema: 1, ID: "beszel", Description: "Server metrics", URL: "https://lab.example:8090", HealthURL: "http://beszel:8090/api/health"},
		{Schema: 1, ID: "android", Container: "redroid", Description: "Android in a container"},
		{Schema: 1, ID: "t3code", Unit: "user:t3code.service", HealthURL: "http://127.0.0.1:3773/"},
		{Schema: 1, ID: "lead", Unit: "user:lead-check.timer", Alert: &no},
		{Schema: 1, ID: "backups", HealthURL: "https://backup.example/health", Alert: &yes, Group: "Offsite"},
		{Schema: 1, ID: "ghost", Container: "ghost"},
	}
	rows := buildServer(containers, manifests, map[string]bool{"jellyfin": true}, &dnsCheck{"1.1.1.1", "example.com"})
	got := byID(rows)
	want := []string{"android", "api-db-1", "backups", "beszel", "crashed", "db", "diun", "ghost", "internet", "jellyfin", "lead", "media", "scratch", "t3code"}
	if len(rows) != len(want) {
		t.Fatalf("rows: %v", rows)
	}
	for _, id := range want {
		if _, ok := got[id]; !ok {
			t.Fatalf("missing %s in %v", id, got)
		}
	}
	for id, tc := range map[string]struct {
		check, group string
		alert        bool
	}{
		"beszel":   {"HTTP", "envy", true},       // the manifest's health URL beats the container state
		"diun":     {"container", "envy", false}, // svc.alert=false
		"android":  {"", "envy", false},          // matched by container name; stopped and on demand
		"scratch":  {"container", "envy", false},
		"crashed":  {"container", "envy", true},
		"jellyfin": {"", "envy", true},
		"db":       {"container", "envy", true},
		"api-db-1": {"container", "envy", true}, // the second "db" goes by its container name
		"media":    {"HTTP", "Media", true},
		"t3code":   {"host", "envy", true}, // a unit and a loopback health URL: the host timer checks it
		"lead":     {"host", "envy", false},
		"backups":  {"HTTP", "Offsite", true},
		"ghost":    {"", "envy", false},
		"internet": {"DNS", "envy", true},
	} {
		s := got[id]
		if s.Check != tc.check || s.Group != tc.group || s.Alert != tc.alert {
			t.Errorf("%s: check=%q group=%q alert=%v, want %q %q %v", id, s.Check, s.Group, s.Alert, tc.check, tc.group, tc.alert)
		}
	}
	if s := got["jellyfin"]; !s.Paused || !strings.Contains(s.Description, "Stopped from the dashboard") {
		t.Errorf("paused row: %+v", s)
	}
	if s := got["android"]; s.Container != "redroid" || !strings.Contains(s.Description, "started when needed") {
		t.Errorf("on-demand row: %+v", s)
	}
	if s := got["beszel"]; s.URL != "https://lab.example:8090" || s.Description != "Server metrics" || s.Container != "beszel-beszel-1" {
		t.Errorf("merged row: %+v", s)
	}
	if s := got["ghost"]; !strings.Contains(s.Description, "No container named ghost") {
		t.Errorf("missing container: %+v", s)
	}

	endpoints := serverEndpoints(rows)
	urls := map[string]map[string]any{}
	for _, e := range endpoints {
		urls[e["name"].(string)] = e
	}
	if len(endpoints) != 11 {
		t.Fatalf("one check per checked row: %d", len(endpoints))
	}
	if u := urls["t3code"]["url"]; u != "http://127.0.0.1:7801/probe/host/t3code" {
		t.Errorf("host probe: %v", u)
	}
	if u := urls["crashed"]["url"]; u != "http://127.0.0.1:7801/probe/container/crashed" || urls["crashed"]["interval"] != "1m" {
		t.Errorf("container probe: %v", urls["crashed"])
	}
	if a := urls["scratch"]["alerts"].([]map[string]any); len(a) != 0 {
		t.Errorf("quiet rows are checked without alerts: %v", a)
	}
	if a := urls["crashed"]["alerts"].([]map[string]any); len(a) != 1 || a[0]["type"] != "telegram" {
		t.Errorf("alerting rows default to telegram: %v", a)
	}
	t.Setenv("SERVER_ALERT_TYPE", "telegram, slack")
	if a := serverEndpoints(rows)[0]["alerts"].([]map[string]any); len(a) != 2 {
		t.Errorf("SERVER_ALERT_TYPE: %v", a)
	}
	t.Setenv("INTERNET_CHECK", "")
	if internetCheck() != nil {
		t.Error("a blank INTERNET_CHECK turns it off")
	}
}

type generatedEndpoint struct {
	Name, Group, URL, Interval string
	Conditions                 []string
	DNS                        map[string]string
	Alerts                     []struct{ Type string }
}

func readGenerated(t *testing.T, path string) []generatedEndpoint {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Endpoints []generatedEndpoint }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Endpoints
}

func TestWriteServerChecksOnlyOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), serverFile)
	rows := buildServer(nil, []serviceManifest{{Schema: 1, ID: "app", HealthURL: "http://app:1/$x"}}, nil, &dnsCheck{"1.1.1.1", "example.com"})
	if changed, err := writeServerChecks(path, rows); err != nil || !changed {
		t.Fatal(changed, err)
	}
	got := readGenerated(t, path)
	if len(got) != 2 || got[0].URL != "http://app:1/$$x" || got[1].DNS["query-name"] != "example.com" || got[1].Conditions[0] != "[DNS_RCODE] == NOERROR" {
		t.Fatalf("generated: %+v", got)
	}
	if changed, _ := writeServerChecks(path, rows); changed {
		t.Fatal("unchanged content must not be rewritten")
	}
	if changed, _ := writeServerChecks(path, nil); !changed || len(readGenerated(t, path)) != 0 {
		t.Fatal("no rows, no checks")
	}
}

func TestNoServerNoChecksFile(t *testing.T) {
	t.Setenv("SERVICES_DIR", "")
	old := control
	control = nil
	t.Cleanup(func() { control = old; setServer(nil) })
	output := filepath.Join(t.TempDir(), serverFile)
	os.WriteFile(output, []byte(`{"endpoints": []}`), 0600)
	newServerWatcher(output).sync(t.Context())
	if _, err := os.Stat(output); !os.IsNotExist(err) || currentServer() != nil {
		t.Fatal("off a server, server.yml is removed and Others has no server rows")
	}
}

func TestProbes(t *testing.T) {
	t.Cleanup(func() { setServer(nil) })
	probe := func(path string) (int, string) {
		w := httptest.NewRecorder()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /probe/{kind}/{name}", handleProbe)
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	setServer(nil)
	if code, _ := probe("/probe/container/x"); code != http.StatusServiceUnavailable {
		t.Fatal("no discovery, no probes")
	}
	healthy := container("app", "running", "always", nil)
	healthy.Status = "Up 2 hours (healthy)"
	sick := container("sick", "running", "always", nil)
	sick.Status = "Up 2 hours (unhealthy)"
	rows := []serverService{
		{ID: "t3code", Unit: "user:t3code.service", HealthURL: "http://127.0.0.1:3773/", Check: "host"},
		{ID: "lead", Unit: "user:lead-check.timer", Check: "host"},
		{ID: "web", HealthURL: "http://web:1/", Check: "HTTP"},
	}
	snap := &serverSnapshot{Services: rows, ContainersAt: time.Now(), Containers: map[string]discoveredContainer{
		"app": healthy, "sick": sick, "gone": container("gone", "exited", "always", nil), "loop": container("loop", "restarting", "always", nil),
	}, Facts: &hostFacts{GeneratedAt: time.Now(), Services: map[string]hostFact{
		"t3code": {Unit: "active", HTTP: 200}, "lead": {Unit: "inactive"},
	}}}
	setServer(snap)
	for path, want := range map[string]int{
		"/probe/container/app":     200,
		"/probe/container/sick":    503,
		"/probe/container/gone":    503,
		"/probe/container/loop":    503,
		"/probe/container/missing": 404,
		"/probe/host/t3code":       200,
		"/probe/host/lead":         503,
		"/probe/host/web":          404, // checked directly by Gatus, not through the host
		"/probe/other/x":           404,
	} {
		if code, body := probe(path); code != want {
			t.Errorf("%s: %d %q, want %d", path, code, body, want)
		}
	}
	snap.Facts.Services["t3code"] = hostFact{Unit: "active", HTTP: 502, Error: "bad gateway"}
	if code, body := probe("/probe/host/t3code"); code != 503 || !strings.Contains(body, "502") {
		t.Errorf("failed health check: %d %q", code, body)
	}
	snap.Facts.GeneratedAt = time.Now().Add(-time.Hour)
	if code, body := probe("/probe/host/lead"); code != 503 || !strings.Contains(body, "dragonfly-facts.timer") {
		t.Errorf("stale facts: %d %q", code, body)
	}
	snap.ContainersAt = time.Now().Add(-time.Hour)
	if code, body := probe("/probe/container/app"); code != 503 || !strings.Contains(body, "socket proxy") {
		t.Errorf("stale container list: %d %q", code, body)
	}
}

func TestServerWatcherFindsContainersAndManifests(t *testing.T) {
	_, dockerServer := newFakeDocker(t)
	newTestControl(t, dockerServer.URL)
	t.Cleanup(func() { setServer(nil) })
	t.Setenv("SERVER_NAME", "envy")
	dir := t.TempDir()
	t.Setenv("SERVICES_DIR", dir)
	t.Setenv("FACTS_FILE", filepath.Join(dir, "absent-facts.json"))
	writeManifest(t, dir, "t3code.json", `{"schema": 1, "id": "t3code", "unit": "user:t3code.service"}`)
	output := filepath.Join(t.TempDir(), serverFile)
	w := newServerWatcher(output)
	w.sync(t.Context())
	snap := currentServer()
	if snap == nil || snap.ContainersAt.IsZero() {
		t.Fatal("no snapshot")
	}
	got := byID(snap.Services)
	// Opted-out "notes" and the finished migration job stay out.
	for _, id := range []string{"immich", "media", "diun", "imgproxy", "dns", "t3code", "internet"} {
		if _, ok := got[id]; !ok {
			t.Errorf("missing %s: %v", id, got)
		}
	}
	if _, ok := got["notes"]; ok {
		t.Error("svc.control=false hides a container everywhere")
	}
	if _, ok := got["app-migrations-1"]; ok {
		t.Error("a finished one-off job is left out")
	}
	if got["media"].Alert != true || got["immich"].Alert != false {
		t.Errorf("alerts follow the restart policy: media=%v immich=%v", got["media"].Alert, got["immich"].Alert)
	}
	if n := len(readGenerated(t, output)); n == 0 {
		t.Fatal("no checks written")
	}
	if len(w.restart) == 0 {
		t.Fatal("restart policies are inspected once and cached")
	}
}

func TestKickRewritesServerChecks(t *testing.T) {
	_, dockerServer := newFakeDocker(t)
	ctl, _ := newTestControl(t, dockerServer.URL)
	ctl.changed = kickServer
	old := serverEvery
	serverEvery = time.Hour // only the kick may rewrite the file
	t.Cleanup(func() { serverEvery = old; setServer(nil) })
	t.Setenv("INTERNET_CHECK", "")
	output := filepath.Join(t.TempDir(), serverFile)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { newServerWatcher(output).run(stop); close(done) }()
	t.Cleanup(func() { close(stop); <-done })
	has := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if raw, err := os.ReadFile(output); err == nil {
				var doc struct{ Endpoints []generatedEndpoint }
				if json.Unmarshal(raw, &doc) == nil {
					found := false
					for _, e := range doc.Endpoints {
						found = found || e.Name == "immich"
					}
					if found == want {
						return
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("server.yml never had immich=%v", want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	has(true)
	if _, err := ctl.act(t.Context(), "immich", "stop"); err != nil {
		t.Fatal(err)
	}
	has(false)
	if _, err := ctl.act(t.Context(), "immich", "start"); err != nil {
		t.Fatal(err)
	}
	has(true)
}

func TestLoadOthers(t *testing.T) {
	old := monitoring
	t.Cleanup(func() { monitoring = old })
	monitoring.Environments = []environmentConfig{{ID: "live", Deployments: []deploymentConfig{{GatusGroup: "Live"}}}}
	t.Setenv("SERVER_NAME", "envy")
	rows := buildServer(nil, []serviceManifest{
		{Schema: 1, ID: "beszel", Description: "Server metrics", URL: "https://lab.example:8090", HealthURL: "http://beszel:8090/api/health"},
		{Schema: 1, ID: "notes"},
		{Schema: 1, ID: "backups", HealthURL: "https://backup.example/", Group: "Offsite"},
	}, nil, &dnsCheck{"1.1.1.1", "example.com"})
	duration := int64(40 * time.Millisecond)
	g := []gatusStatus{
		{Key: "envy_beszel", Name: "beszel", Group: "envy", Results: []gatusResult{{Success: true, Timestamp: time.Now(), Duration: &duration}}},
		{Name: "internet", Group: "envy", Results: []gatusResult{{Success: false, Timestamp: time.Now()}}},
		{Name: "old-app", Group: "envy", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
		{Name: "Zulu", Group: "Network", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
		{Name: "router", Group: "Network", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
		{Name: "site", Group: "Live"},
	}
	env := loadOthers(g, &serverSnapshot{Services: rows})
	var groups []string
	for _, gr := range env.Groups {
		groups = append(groups, gr.Label)
	}
	if strings.Join(groups, ",") != "envy,Offsite,Network" || env.Label != "Dev" {
		t.Fatalf("group order: %v (%s)", groups, env.Label)
	}
	var labels []string
	for _, s := range env.Services {
		labels = append(labels, s.Label)
	}
	// A to Z, ignoring case, whatever the source.
	if strings.Join(labels, ",") != "backups,beszel,internet,notes,old-app,router,Zulu" {
		t.Fatalf("row order: %v", labels)
	}
	got := map[string]deploymentStatus{}
	for _, s := range env.Services {
		got[s.Label] = s
	}
	if b := got["beszel"]; b.State != "ok" || b.LatencyMs != 40 || b.SignIn != "https://lab.example:8090" || b.Status != "/gatus/endpoints/envy_beszel" || !strings.HasPrefix(b.Description, "Server metrics · ") {
		t.Fatalf("beszel: %+v", b)
	}
	if n := got["notes"]; n.MeasurementSource != "none" {
		t.Fatalf("a service without a check: %+v", n)
	}
	if i := got["internet"]; i.State != "down" {
		t.Fatalf("internet: %+v", i)
	}
	if o := got["old-app"]; !strings.HasPrefix(o.Description, "No longer found on this server") {
		t.Fatalf("old-app: %+v", o)
	}
	if _, ok := got["site"]; ok {
		t.Fatal("Live checks stay on the Live tab")
	}
	if empty := loadOthers(nil, nil); len(empty.Services) != 0 || len(empty.Groups) != 0 || empty.ID != "others" {
		t.Fatalf("empty: %+v", empty)
	}
}
