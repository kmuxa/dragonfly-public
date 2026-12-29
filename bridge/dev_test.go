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

// nativeHost stands in for dragonfly-control.path and control.py: it answers
// each request in CONTROL_DIR with ok, then removes it.
func nativeHost(t *testing.T, ok bool, message string) (dir string, seen *[]nativeRequest) {
	t.Helper()
	dir = t.TempDir()
	results := filepath.Join(t.TempDir(), "control.json")
	t.Setenv("CONTROL_DIR", dir)
	t.Setenv("CONTROL_RESULTS", results)
	var got []nativeRequest
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		answered := map[string]nativeResult{}
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
			for _, p := range paths {
				raw, err := os.ReadFile(p)
				os.Remove(p)
				var req nativeRequest
				if err != nil || json.Unmarshal(raw, &req) != nil {
					continue
				}
				got = append(got, req)
				answered[req.Nonce] = nativeResult{ID: req.ID, Action: req.Action, OK: ok, Message: message, At: time.Now()}
				body, _ := json.Marshal(map[string]any{"results": answered})
				os.WriteFile(results, body, 0o644)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return dir, &got
}

func withServer(t *testing.T, snap *serverSnapshot) {
	t.Helper()
	old := currentServer()
	setServer(snap)
	t.Cleanup(func() { setServer(old) })
}

var nativeManifests = []serviceManifest{
	{Schema: 1, ID: "ollama", Unit: "user:ollama.service"},
	{Schema: 1, ID: "web", Unit: "user:web.service", Container: "web"}, // runs in a container: Docker controls it
	{Schema: 1, ID: "notes"},                                           // no unit: nothing to control
}

func TestAttachControlsJoinsContainersAndUnits(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	nativeHost(t, true, "")
	snap := &serverSnapshot{
		Services:  buildServer(nil, nativeManifests, nil, nil),
		Manifests: nativeManifests,
		Facts:     &hostFacts{GeneratedAt: time.Now(), Services: map[string]hostFact{"ollama": {Unit: "inactive"}}},
	}
	snap.Services = append(snap.Services, serverService{ID: "immich", Label: "immich", Group: "envy", Container: "immich", State: "running"})
	env := loadOthers(nil, snap)
	if err := ctl.state.mark(nativeMarkTag+"ollama", []string{"ollama"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	attachControls(&env, []containerRow{{Name: "immich", Running: true, Image: "immich:1"}}, snap, ctl.state.read())
	got := map[string]*rowControl{}
	for _, s := range env.Services {
		got[s.Label] = s.Control
	}
	if c := got["immich"]; c == nil || c.Kind != "container" || c.Action != "/api/containers/immich" || !c.Running || c.Image != "immich:1" {
		t.Fatalf("container row: %+v", c)
	}
	if c := got["ollama"]; c == nil || c.Kind != "service" || c.Action != "/api/services/ollama" || c.Running || !c.StoppedByYou || c.State != "inactive" || c.Status != "user:ollama.service" {
		t.Fatalf("native row: %+v", c)
	}
	if got["web"] != nil || got["notes"] != nil {
		t.Fatalf("no controls without a container or a native unit: %+v %+v", got["web"], got["notes"])
	}

	// Without CONTROL_DIR only containers get buttons.
	t.Setenv("CONTROL_DIR", "")
	env = loadOthers(nil, snap)
	attachControls(&env, nil, snap, nil)
	for _, s := range env.Services {
		if s.Control != nil {
			t.Fatalf("native control is off: %+v", s)
		}
	}
}

func TestHandleDevWithoutControl(t *testing.T) {
	old := control
	control = nil
	t.Cleanup(func() { control = old })
	t.Setenv("GATUS_API_URL", "http://127.0.0.1:1/none")
	withServer(t, &serverSnapshot{Services: []serverService{{ID: "b", Label: "b", Group: "envy"}, {ID: "A", Label: "A", Group: "envy"}}})
	w := httptest.NewRecorder()
	handleDev(w, httptest.NewRequest("GET", "/dev", nil))
	var resp devResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK {
		t.Fatal(w.Code, err)
	}
	if resp.Control || resp.Disk != nil || len(resp.Environment.Services) != 2 || resp.Environment.Services[0].Label != "A" || resp.Environment.Services[0].Control != nil {
		t.Fatalf("dev without control: %s", w.Body.String())
	}
}

func TestNativeControlThroughTheGateway(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, kicks := newTestControl(t, server.URL)
	_, seen := nativeHost(t, true, "")
	withServer(t, &serverSnapshot{Manifests: nativeManifests})
	glance, _ := glanceStub(t)
	gateway := newGateway(glance, glance, nil, ctl, nil)

	w := post(gateway, "/api/services/ollama/stop", testOrigin, "session=valid", testOrigin+"/apps")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/apps" {
		t.Fatalf("stop: %d %q %s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	if len(*seen) != 1 || (*seen)[0].ID != "ollama" || (*seen)[0].Action != "stop" || len((*seen)[0].Nonce) != 24 {
		t.Fatalf("request: %+v", *seen)
	}
	if m, ok := ctl.state.read()[nativeMarkTag+"ollama"]; !ok || strings.Join(m.Checks, ",") != "ollama" || *kicks == 0 {
		t.Fatalf("stop pauses its check: %+v", ctl.state.read())
	}
	if !stoppedChecks()["ollama"] {
		t.Fatal("the stopped service's check is paused")
	}
	if ctl.flash.Message != "ollama stopped · its checks pause until you start it" || !ctl.flash.OK {
		t.Fatalf("flash: %+v", ctl.flash)
	}

	w = post(gateway, "/api/services/ollama/start", testOrigin, "session=valid", testOrigin+"/apps")
	if w.Code != http.StatusSeeOther || len(ctl.state.read()) != 0 || ctl.flash.Message != "ollama started" {
		t.Fatalf("start clears the mark: %d %+v %+v", w.Code, ctl.state.read(), ctl.flash)
	}

	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/services/web/stop", 403},     // a container: Docker controls it
		{"/api/services/notes/stop", 403},   // no unit
		{"/api/services/ghost/stop", 403},   // no manifest
		{"/api/services/ollama/pause", 400}, // not an action
		{"/api/services/.x/stop", 400},      // not an id
	} {
		before := len(*seen)
		if w := post(gateway, tc.path, testOrigin, "session=valid", testOrigin+"/apps"); w.Code != tc.status || len(*seen) != before {
			t.Errorf("%s: %d, want %d; requests %d", tc.path, w.Code, tc.status, len(*seen)-before)
		}
	}
	if w := post(gateway, "/api/services/ollama/stop", "https://evil.example", "session=valid", ""); w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", w.Code)
	}
}

func TestNativeControlFailureAndSilence(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	withServer(t, &serverSnapshot{Manifests: nativeManifests})

	nativeHost(t, false, "Failed to stop ollama.service: Access denied")
	if _, err := ctl.actNative(t.Context(), "ollama", "stop"); err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("host refusal: %v", err)
	}
	if len(ctl.state.read()) != 0 {
		t.Fatal("a failed stop leaves the check on")
	}

	// Nobody on the host: the request is taken back.
	dir := t.TempDir()
	t.Setenv("CONTROL_DIR", dir)
	t.Setenv("CONTROL_RESULTS", filepath.Join(dir, "none.json"))
	old := nativeWait
	nativeWait = 300 * time.Millisecond
	t.Cleanup(func() { nativeWait = old })
	if _, err := ctl.actNative(t.Context(), "ollama", "stop"); err == nil || !strings.Contains(err.Error(), "dragonfly-control.path") {
		t.Fatalf("no answer: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 || len(ctl.state.read()) != 0 {
		t.Fatalf("request withdrawn and mark cleared: %v %v", left, ctl.state.read())
	}
}

func TestReconcileNative(t *testing.T) {
	_, server := newFakeDocker(t)
	ctl, _ := newTestControl(t, server.URL)
	old := time.Now().Add(-markGrace - time.Minute)
	ctl.state.mark(nativeMarkTag+"ollama", []string{"ollama"}, old)
	ctl.state.mark(nativeMarkTag+"fresh", []string{"fresh"}, time.Now())
	ctl.state.mark("jellyfin", []string{"jellyfin"}, old) // a container's: left to reconcile()
	reconcileNative(&hostFacts{GeneratedAt: time.Now(), Services: map[string]hostFact{
		"ollama": {Unit: "active"}, "fresh": {Unit: "active"}, "jellyfin": {Unit: "active"},
	}})
	marks := ctl.state.read()
	if _, ok := marks[nativeMarkTag+"ollama"]; ok {
		t.Fatal("a service running again gets its checks back")
	}
	if _, ok := marks[nativeMarkTag+"fresh"]; !ok {
		t.Fatal("a stop still in progress keeps its mark")
	}
	if _, ok := marks["jellyfin"]; !ok {
		t.Fatal("container marks are not touched")
	}
}

func TestSortProviders(t *testing.T) {
	list := []serviceStatus{
		{Label: "Vercel", Category: "Hosting & Compute"}, {Label: "MEGA", Category: "Storage"},
		{Label: "azure", Category: "Hosting & Compute"}, {Label: "Codex", Category: "AI"},
		{Label: "ChatGPT", Category: "AI"}, {Label: "Degoo", Category: "Storage"},
	}
	sortProviders(list)
	var got []string
	for _, s := range list {
		got = append(got, s.Category+"/"+s.Label)
	}
	if strings.Join(got, ",") != "AI/ChatGPT,AI/Codex,Hosting & Compute/azure,Hosting & Compute/Vercel,Storage/Degoo,Storage/MEGA" {
		t.Fatalf("order: %v", got)
	}
}

func TestStoppedDevRowKeepsItsControls(t *testing.T) {
	withServer(t, &serverSnapshot{Services: []serverService{{ID: "db", Label: "db", Container: "app-db-1", State: "exited"}}})
	if !shown("app-db-1", "exited", nil, nil) {
		t.Fatal("a stopped container listed in Dev can be started")
	}
	if shown("migrate-1", "exited", nil, nil) {
		t.Fatal("a finished one-off job stays out")
	}
	if shown("app-db-1", "exited", map[string]string{controlLabel: "false"}, nil) {
		t.Fatal("svc.control=false still hides it")
	}
}
