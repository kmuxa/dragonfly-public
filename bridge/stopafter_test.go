package main

import (
	"strings"
	"testing"
	"time"
)

func TestStopAfter(t *testing.T) {
	for raw, want := range map[string]time.Duration{"12h": 12 * time.Hour, " 90m ": 90 * time.Minute, "": 0, "soon": 0, "-3h": 0, "5s": 0, "0": 0} {
		if got := stopAfter(map[string]string{stopAfterLabel: raw}); got != want {
			t.Errorf("%q: %v, want %v", raw, got, want)
		}
	}
}

// An app past its svc.stop-after stops whole, once, and quietly; one within its
// time, one without the label and a protected one keep running.
func TestStopOverdue(t *testing.T) {
	f, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	labels := func(project, service, after string) map[string]string {
		l := map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": service}
		if after != "" {
			l[stopAfterLabel] = after
		}
		return l
	}
	hours := func(n int) time.Time { return time.Now().Add(-time.Duration(n) * time.Hour) }
	f.mu.Lock()
	f.containers = []*fakeContainer{
		{id: "a1", name: "shop-web-1", image: "example/web", state: "running", started: hours(13), labels: labels("shop", "web", "12h")},
		{id: "a2", name: "shop-db-1", image: "example/db", state: "running", started: hours(13), labels: labels("shop", "db", "")},
		{id: "b1", name: "young", image: "example/young", state: "running", started: hours(2), labels: labels("young", "web", "12h")},
		{id: "c1", name: "always", image: "example/always", state: "running", started: hours(500), labels: labels("always", "web", "")},
		{id: "d1", name: "dns", image: "adguard/adguardhome", state: "running", started: hours(500), labels: labels("dns", "dns", "1h")},
	}
	f.mu.Unlock()
	old := currentServer()
	t.Cleanup(func() { setServer(old) })
	w := newServerWatcher("")
	w.sync(t.Context())
	list, err := ctl.docker.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctl.stopOverdue(t.Context(), list)
	got := strings.Join(f.posts(), " ")
	if want := "POST " + dockerAPIVersion + "/containers/a1/stop POST " + dockerAPIVersion + "/containers/a2/stop"; got != want && got != "POST "+dockerAPIVersion+"/containers/a2/stop POST "+dockerAPIVersion+"/containers/a1/stop" {
		t.Fatalf("stops: %s", got)
	}
	marks := ctl.state.read()
	if len(marks) != 2 || !marks["shop-web-1"].Timed || !marks["shop-db-1"].Timed {
		t.Fatalf("marks: %+v", marks)
	}
	p := servicePill(&rowControl{containerRow: containerRow{State: "exited", TimedOut: true, StopAfter: "12h"}}, false)
	if p.Tone != "idle" || p.Text != "Off" || !strings.Contains(p.Title, "12h") {
		t.Fatalf("pill: %+v", p)
	}
}

func TestOffIsNotDown(t *testing.T) {
	stopped := &rowControl{containerRow: containerRow{State: "exited"}}
	if p := servicePill(stopped, true); p.Tone != "idle" || p.Text != "Off" {
		t.Fatalf("may be off: %+v", p)
	}
	if p := servicePill(stopped, false); p.Tone != "bad" || p.Text != "Stopped" {
		t.Fatalf("should run: %+v", p)
	}
}

// An installer's manifest names the Compose project: it describes the main
// container, whose own names stay clear ("shop-dev-web", "shop-dev-api").
func TestManifestOfAWholeProject(t *testing.T) {
	c := func(name, service string, more map[string]string) discoveredContainer {
		labels := map[string]string{"com.docker.compose.project": "shop-dev", "com.docker.compose.service": service}
		for k, v := range more {
			labels[k] = v
		}
		return discoveredContainer{dockerContainer: dockerContainer{ID: name, Names: []string{"/" + name}, State: "running", Labels: labels}, restart: "on-failure"}
	}
	containers := []discoveredContainer{
		c("shop-dev-api", "app", map[string]string{nameLabel: "API"}),
		c("shop-dev-web", "web", map[string]string{nameLabel: "Web", appLabel: "Shop (dev)"}),
		c("shop-dev-db-1", "db", nil),
	}
	manifests := []serviceManifest{{Schema: 1, ID: "shop-dev", Container: "shop-dev", URL: "https://shop.example"}, {Schema: 1, ID: "gone", Container: "gone"}}
	rows := buildServer(containers, manifests, nil, nil)
	var main serverService
	for _, app := range groupApps(rows) {
		if s := rows[app.Main]; s.ID == "shop-dev" {
			main = s
			if len(app.Parts) != 2 {
				t.Fatalf("parts: %+v", app)
			}
		}
	}
	if main.Container != "shop-dev-web" || main.URL == "" || !main.Manifest || main.Alert {
		t.Fatalf("main: %+v", main)
	}
	if displayName(main, true) != "Shop (dev)" || partName(main) != "Web" {
		t.Fatalf("names: %q, %q", displayName(main, true), partName(main))
	}
	// A container of that very name still wins.
	containers = append(containers, c("shop-dev", "proxy", nil))
	for _, s := range buildServer(containers, manifests, nil, nil) {
		if s.ID == "shop-dev" && s.Container != "shop-dev" {
			t.Fatalf("exact name: %+v", s)
		}
	}
}
