package main

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func composeRow(id, project, service string, more func(*serverService)) serverService {
	s := serverService{ID: id, Label: id, Group: "envy", Container: project + "-" + service + "-1", State: "running", Project: project, Compose: service, Image: "example/" + service}
	if more != nil {
		more(&s)
	}
	return s
}

func appNames(services []serverService) map[string][]string {
	out := map[string][]string{}
	for _, a := range groupApps(services) {
		parts := []string{}
		for _, i := range a.Parts {
			parts = append(parts, services[i].ID)
		}
		out[services[a.Main].ID] = parts
	}
	return out
}

func TestGroupApps(t *testing.T) {
	manifest := func(s *serverService) { s.Manifest = true }
	services := []serverService{
		composeRow("backup", "shop", "backup", nil),
		composeRow("shop-db", "shop", "db", nil),
		composeRow("shop-web", "shop", "web", nil),                                                            // no manifest: "web" is the app
		composeRow("dash", "dash", "dash", nil),                                                               // named like its project
		composeRow("dash-files", "dash", "browser", manifest),                                                 // its own manifest: its own card
		composeRow("sync", "dash", "sync", func(s *serverService) { s.Parent = "dash-files" }),                // says whose it is
		{ID: "t3code", Label: "t3code", Group: "envy", Unit: "user:t3code.service", Manifest: true},           // native
		{ID: "lead", Label: "lead", Group: "envy", Unit: "user:lead.timer", Parent: "T3Code", Manifest: true}, // of a native one
		{ID: "lost", Label: "lost", Group: "envy", Unit: "user:lost.service", Parent: "gone", Manifest: true}, // its parent isn't there
		{ID: "a", Label: "a", Group: "envy", Parent: "b"}, {ID: "b", Label: "b", Group: "envy", Parent: "a"},  // each other's
		{ID: "far", Label: "far", Group: "other", Parent: "t3code"},                          // another heading
		composeRow("shop-web2", "shop", "web", func(s *serverService) { s.Group = "other" }), // likewise
	}
	want := map[string][]string{
		"shop-web": {"backup", "shop-db"}, "dash": {}, "dash-files": {"sync"}, "t3code": {"lead"}, "lost": {}, "a": {}, "b": {}, "far": {}, "shop-web2": {},
	}
	if got := appNames(services); !reflect.DeepEqual(got, want) {
		t.Fatalf("apps:\n got %v\nwant %v", got, want)
	}
}

func TestStartOrder(t *testing.T) {
	services := []serverService{
		{ID: "timer", Unit: "user:x.timer"},
		composeRow("web", "shop", "web", func(s *serverService) { s.DependsOn = []string{"api"} }),
		composeRow("api", "shop", "api", func(s *serverService) { s.DependsOn = []string{"db", "migrations", "web"} }), // a loop doesn't hang
		composeRow("db", "shop", "db", nil),
	}
	got := []string{}
	for _, i := range startOrder(services, []int{1, 0, 2, 3}) {
		got = append(got, services[i].ID)
	}
	if strings.Join(got, ",") != "db,api,web,timer" {
		t.Fatalf("order: %v", got)
	}
}

// appFixture is a control with an app of three containers, one of them protected.
func appFixture(t *testing.T) (*fakeDocker, http.Handler) {
	t.Helper()
	f, server := newFakeDocker(t)
	labels := func(service, needs string) map[string]string {
		return map[string]string{"com.docker.compose.project": "shop", "com.docker.compose.service": service, "com.docker.compose.depends_on": needs}
	}
	f.mu.Lock()
	f.containers = append(f.containers,
		&fakeContainer{id: "111111111111aaaa", name: "shop-web-1", image: "shop:local", state: "running", restart: "always", labels: labels("web", "db:service_healthy:false")},
		&fakeContainer{id: "222222222222aaaa", name: "shop-db-1", image: "postgres:17", state: "running", restart: "always", labels: labels("db", "")},
		&fakeContainer{id: "333333333333aaaa", name: "shop-dns-1", image: "adguard/adguardhome", state: "running", restart: "always", labels: labels("dns", "")},
	)
	f.mu.Unlock()
	ctl, _ := newTestControl(t, server.URL)
	snap := &serverSnapshot{Containers: map[string]discoveredContainer{}, ContainersAt: time.Now()}
	list, err := ctl.docker.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var found []discoveredContainer
	for _, c := range list {
		d := discoveredContainer{dockerContainer: c, restart: "always"}
		found = append(found, d)
		snap.Containers[c.name()] = d
	}
	snap.Services = buildServer(found, nil, nil, nil)
	withServer(t, snap)
	glance, _ := glanceStub(t)
	return f, newGateway(glance, glance, nil, ctl, nil)
}

func (f *fakeDocker) actions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if strings.HasPrefix(r, "POST ") {
			out = append(out, strings.TrimPrefix(r, "POST "+dockerAPIVersion+"/containers/"))
		}
	}
	return out
}

func TestActOnAWholeApp(t *testing.T) {
	f, gateway := appFixture(t)
	w := post(gateway, "/api/apps/web/stop", testOrigin, "session=valid", testOrigin+"/apps")
	if w.Code != http.StatusSeeOther {
		t.Fatalf("stop: %d %s", w.Code, w.Body.String())
	}
	// The web goes before the database it needs; the protected part is left alone.
	if got := strings.Join(f.actions(), " "); got != "111111111111aaaa/stop 222222222222aaaa/stop" {
		t.Fatalf("stop order: %s", got)
	}
	for _, tc := range []struct {
		path, origin, cookie string
		status               int
	}{
		{"/api/apps/web/stop", "https://evil.example", "session=valid", 403},
		{"/api/apps/web/stop", testOrigin, "", 401},
		{"/api/apps/web/pause", testOrigin, "session=valid", 400},
		{"/api/apps/ghost/stop", testOrigin, "session=valid", 403},
		{"/api/apps/dns/stop", testOrigin, "session=valid", 403}, // a protected app
	} {
		before := len(f.actions())
		if w := post(gateway, tc.path, tc.origin, tc.cookie, testOrigin+"/apps"); w.Code != tc.status || len(f.actions()) != before {
			t.Errorf("%s: %d, want %d", tc.path, w.Code, tc.status)
		}
	}
}

func TestStoppingAnAppReportsWhereItFailed(t *testing.T) {
	f, gateway := appFixture(t)
	f.failStop = true
	post(gateway, "/api/apps/web/stop", testOrigin, "session=valid", testOrigin+"/apps")
	if got := len(f.actions()); got != 1 {
		t.Fatalf("it goes on after a failure: %d requests", got)
	}
}

func TestHistoryKeepsAnHour(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	h := newHistory(path)
	start := time.Now().Add(-80 * time.Minute)
	for i := 0; i < 80; i++ {
		h.add("web", float64(i), float64(i*10), 0, start.Add(time.Duration(i)*time.Minute))
	}
	h.add("old", 1, 1, 0, start)
	s := h.get("web")
	if len(s.CPU) != historyKeep || s.CPU[0] != 20 || s.Mem[59] != 790 {
		t.Fatalf("window: %d %v", len(s.CPU), s.CPU[:2])
	}
	if len(h.get("old").CPU) != 0 {
		t.Fatal("a container that went away has no chart")
	}
	h.save()
	again := newHistory(path)
	if len(again.get("web").CPU) != historyKeep || again.all["old"] != nil {
		t.Fatalf("after a restart: %+v", again.all)
	}
	h.add("web", 5, 5, 0, time.Now().Add(time.Hour))
	if n := len(h.all["web"].CPU); n != 1 {
		t.Fatalf("a long silence starts the chart again: %d", n)
	}
	os.WriteFile(path, []byte("{broken"), 0600)
	if len(newHistory(path).all) != 0 {
		t.Fatal("a broken file is an empty history")
	}
}

func TestHostReading(t *testing.T) {
	proc, sys := t.TempDir(), t.TempDir()
	write := func(path, body string) {
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(proc+"/stat", "cpu  100 0 100 800 0 0 0 0 50 0\ncpu0 1 2 3 4\n")
	write(proc+"/meminfo", "MemTotal:       1000 kB\nMemFree: 10 kB\nMemAvailable:    400 kB\n")
	write(sys+"/class/hwmon/hwmon0/name", "nvme\n")
	write(sys+"/class/hwmon/hwmon0/temp1_input", "90000\n")
	write(sys+"/class/hwmon/hwmon1/name", "coretemp\n")
	write(sys+"/class/hwmon/hwmon1/temp1_input", "51000\n")
	write(sys+"/class/hwmon/hwmon1/temp2_input", "53500\n")
	h := &hostMeter{proc: proc, sys: sys, disk: proc}
	if r := h.read(); r.HasCPU || r.MemUsed != 600<<10 || r.MemTotal != 1000<<10 || r.Temp != 53.5 || r.DiskTotal == 0 {
		t.Fatalf("first: %+v", r)
	}
	write(proc+"/stat", "cpu  150 0 100 950 0 0 0 0 50 0\n")
	if r := h.read(); !r.HasCPU || r.CPU != 25 {
		t.Fatalf("50 busy of 200: %+v", r)
	}
	if r := (&hostMeter{proc: "/none", sys: "/none", disk: "/none"}).read(); r.HasCPU || r.MemTotal != 0 || r.Temp != 0 {
		t.Fatalf("nothing to read: %+v", r)
	}
}
