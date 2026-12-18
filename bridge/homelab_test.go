package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadHomelab(t *testing.T) {
	inv, err := readHomelab("testdata/homelab.json")
	if err != nil {
		t.Fatalf("unknown keys must be tolerated: %v", err)
	}
	if len(inv.Services) != 2 || inv.Services[0].HealthURL != "http://beszel:8090/api/health" || inv.Services[1].HealthURL != "" || len(inv.Checks) != 2 {
		t.Fatalf("inventory: %+v", inv)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"schema":    `{"schema": 2, "services": []}`,
		"missing":   `{"services": []}`,
		"broken":    `{"schema": 1,`,
		"duplicate": `{"schema": 1, "services": [{"id": "a"}, {"id": "a"}]}`,
		"empty-id":  `{"schema": 1, "services": [{"id": ""}]}`,
		"bad-url":   `{"schema": 1, "services": [{"id": "a", "healthUrl": "file:///etc/passwd"}]}`,
	} {
		path := filepath.Join(dir, name+".json")
		os.WriteFile(path, []byte(body), 0600)
		if _, err := readHomelab(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := readHomelab(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("missing file accepted")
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

func TestHomelabGeneratedChecks(t *testing.T) {
	inv, err := readHomelab("testdata/homelab.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), homelabFile)
	changed, err := writeHomelabChecks(path, inv)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	got := readGenerated(t, path)
	if len(got) != 2 {
		t.Fatalf("one check per app with a healthUrl plus the DNS check, unknown types skipped: %+v", got)
	}
	app, dns := got[0], got[1]
	if app.Name != "beszel" || app.Group != homelabGroup || app.Interval != "2m" || app.Conditions[0] != "[STATUS] == 200" || len(app.Alerts) != 1 || app.Alerts[0].Type != "telegram" {
		t.Fatalf("app check: %+v", app)
	}
	if dns.Name != "internet" || dns.URL != "1.1.1.1" || dns.Interval != "5m" || dns.DNS["query-name"] != "example.com" || dns.DNS["query-type"] != "A" || dns.Conditions[0] != "[DNS_RCODE] == NOERROR" {
		t.Fatalf("dns check: %+v", dns)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Fatal("generated file must be private")
	}
	if changed, _ := writeHomelabChecks(path, inv); changed {
		t.Fatal("unchanged inventory must not rewrite the file (Gatus would reload)")
	}
	t.Setenv("HOMELAB_ALERT_TYPE", "telegram, slack")
	writeHomelabChecks(path, inv)
	if alerts := readGenerated(t, path)[0].Alerts; len(alerts) != 2 || alerts[1].Type != "slack" {
		t.Fatalf("alert list: %+v", alerts)
	}
	if changed, err := writeHomelabChecks(path, nil); err != nil || !changed {
		t.Fatal("nil inventory must remove the file")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file still present")
	}
}

func TestHomelabWatcher(t *testing.T) {
	t.Cleanup(func() { setHomelab(nil) })
	dir := t.TempDir()
	inventory := filepath.Join(dir, "monitoring.json")
	output := filepath.Join(dir, homelabFile)
	own := filepath.Join(dir, "custom.yml")
	os.WriteFile(own, []byte("endpoints: []\n"), 0600)
	w := &homelabWatcher{inventory: inventory, output: output}

	w.sync()
	if _, err := os.Stat(output); !os.IsNotExist(err) || currentHomelab() != nil {
		t.Fatal("missing inventory must generate nothing")
	}
	write := func(body string, at time.Time) {
		os.WriteFile(inventory, []byte(body), 0600)
		os.Chtimes(inventory, at, at)
	}
	base := time.Now().Add(-time.Hour)
	write(`{"schema":1,"services":[{"id":"beszel","healthUrl":"http://beszel:8090/api/health"}]}`, base)
	w.sync()
	if got := readGenerated(t, output); len(got) != 1 || got[0].Name != "beszel" {
		t.Fatalf("first inventory: %+v", got)
	}
	write(`{"schema":1,"services":[{"id":"beszel","healthUrl":"http://beszel:8090/api/health"},{"id":"dozzle","healthUrl":"http://dozzle:8080/healthcheck"}]}`, base.Add(time.Minute))
	w.sync()
	if got := readGenerated(t, output); len(got) != 2 || got[1].Name != "dozzle" {
		t.Fatalf("new app must be picked up without a restart: %+v", got)
	}
	write(`{"schema":2,"services":[]}`, base.Add(2*time.Minute))
	w.sync()
	if got := readGenerated(t, output); len(got) != 2 || len(currentHomelab().Services) != 2 {
		t.Fatal("rejected inventory must keep the previous checks")
	}
	os.Remove(inventory)
	w.sync()
	if _, err := os.Stat(output); !os.IsNotExist(err) || currentHomelab() != nil {
		t.Fatal("removed inventory must remove its checks")
	}
	if raw, _ := os.ReadFile(own); string(raw) != "endpoints: []\n" {
		t.Fatal("the generator must never touch files it does not own")
	}
}

func TestLoadOthers(t *testing.T) {
	old := monitoring
	t.Cleanup(func() { monitoring = old })
	monitoring = monitoringConfig{Environments: []environmentConfig{{ID: "live", Deployments: []deploymentConfig{{ID: "web", GatusName: "web", GatusGroup: "Live"}}}}}
	t.Setenv("DF_RENDER_URL", "https://dragonfly.onrender.com")
	inv, err := readHomelab("testdata/homelab.json")
	if err != nil {
		t.Fatal(err)
	}
	duration := int64(40 * time.Millisecond)
	g := []gatusStatus{
		{Name: "web", Group: "Live", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
		{Key: "home-lab_beszel", Name: "beszel", Group: homelabGroup, Results: []gatusResult{{Success: true, Timestamp: time.Now(), Duration: &duration}}},
		{Name: "internet", Group: homelabGroup, Results: []gatusResult{{Success: false, Timestamp: time.Now()}}},
		{Name: "Render", Group: mirrorGroup, Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
		{Name: "nas", Group: "Mine", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}},
	}
	env := loadOthers(g, inv)
	labels := []string{}
	for _, group := range env.Groups {
		labels = append(labels, group.Label)
	}
	if strings.Join(labels, ",") != "Home lab,Dragonfly mirrors,Mine" {
		t.Fatalf("groups: %v", labels)
	}
	byName := map[string]deploymentStatus{}
	for _, s := range env.Services {
		byName[s.Label] = s
		if s.Group == "Live" {
			t.Fatal("Live checks belong to their own tab")
		}
	}
	beszel := byName["beszel"]
	if beszel.State != "ok" || beszel.LatencyMs != 40 || beszel.SignIn != "https://homelab.example.ts.net:8090" || beszel.Status != "/gatus/endpoints/home-lab_beszel" || beszel.Name != "home-lab_beszel" {
		t.Fatalf("beszel: %+v", beszel)
	}
	if beszel.IconURL != iconURL("di:beszel") || !strings.Contains(beszel.IconFallback, "@mdi") {
		t.Fatalf("icons: %+v", beszel)
	}
	diun := byName["diun"]
	if diun.MeasurementSource != "none" || diun.State != "unknown" || diun.Status != "" || diun.MeasuredAt != nil || diun.SignIn != "" {
		t.Fatalf("app without a healthUrl: %+v", diun)
	}
	if internet := byName["internet"]; internet.State != "down" || !strings.Contains(internet.Description, "DNS check failed") {
		t.Fatalf("internet: %+v", internet)
	}
	if render := byName["Render"]; render.SignIn != "https://dragonfly.onrender.com" || render.Group != mirrorGroup || render.State != "ok" {
		t.Fatalf("mirror: %+v", render)
	}
	if nas := byName["nas"]; nas.Group != "Mine" || nas.State != "ok" {
		t.Fatalf("extra check: %+v", nas)
	}
	if _, ok := byName["future"]; ok {
		t.Fatal("unsupported check types are not shown")
	}
	if empty := loadOthers(nil, nil); len(empty.Services) != 0 || len(empty.Groups) != 0 || empty.ID != "others" {
		t.Fatalf("empty: %+v", empty)
	}
}
