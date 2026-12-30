package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func useMonitoring(t *testing.T) {
	t.Helper()
	cfg, err := readMonitoring("../config/monitoring.json")
	if err != nil {
		t.Fatal(err)
	}
	old := monitoring
	monitoring = cfg
	t.Cleanup(func() { monitoring = old })
}
func TestMonitoringInventory(t *testing.T) {
	useMonitoring(t)
	got := map[string][]string{}
	for _, p := range monitoring.Providers {
		if !p.NewsOnly {
			got[p.Category] = append(got[p.Category], p.ID)
		}
	}
	want := map[string][]string{
		"Money": {"WISE"}, "Security": {"BITWARDEN"},
		"AI": {"CHATGPT", "CODEX", "CLAUDE"}, "Storage": {"DEGOO", "FILEN", "MEGA", "GDRIVE"},
		"Everyday":          {"TODOIST", "TELEGRAM", "ZOHO"},
		"Hosting & Compute": {"RENDER", "VERCEL", "AZURE", "GITHUB", "CLOUDFLARE", "FIREBASE", "FCM", "SPACESHIP", "TWILIO"},
		"Databases":         {"SUPABASE", "ATLAS", "ASTRA", "REDIS"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("category membership: %v", got)
	}
	wantLabels := [][]string{{"example.com", "blog.example.com", "docs.example.com", "shop.example.com", "Example API", "app.example.com", "Worker", "ntfy", "NATS"}, {"staging.example.com", "blog.staging.example.com", "docs.staging.example.com", "shop.staging.example.com", "Preview", "Example API", "Worker", "ntfy", "Dragonfly", "NATS"}}
	for i, e := range monitoring.Environments {
		labels := []string{}
		for _, d := range e.Deployments {
			labels = append(labels, d.Label)
			if d.ID == "api" && (len(d.Dependencies) != 7 || !d.Featured) {
				t.Fatalf("example API must be featured with its dependencies: %+v", d)
			}
			if d.ID != "api" && d.Featured {
				t.Fatalf("only the example API is featured: %+v", d)
			}
			if d.ID == "worker" && (len(d.Dependencies) != 1 || d.Dependencies[0].ID != "mongo") {
				t.Fatal("Worker MongoDB missing")
			}
			if d.URL != "" || d.LegacyURL != "" || d.LegacyHealth != "" || d.LegacyHealthFallback != "" {
				t.Fatalf("example deployments must not check anything until configured: %+v", d)
			}
		}
		if !reflect.DeepEqual(labels, wantLabels[i]) {
			t.Fatalf("inventory %s: %v", e.ID, labels)
		}
	}
}
func TestDeploymentEnvironmentIsolation(t *testing.T) {
	t.Setenv("LEGACY_STAGING_HEALTH_URL", "https://legacy.example/health")
	t.Setenv("DEPLOY_STAGING_WORKER_URL", "https://stage.example")
	t.Setenv("DEPLOY_LIVE_WORKER_URL", "https://live.example")
	live := deploymentConfig{ID: "worker", URLEnv: "DEPLOY_LIVE_WORKER_URL", HealthEnv: "DEPLOY_LIVE_WORKER_HEALTH_URL"}
	staging := deploymentConfig{ID: "worker", URLEnv: "DEPLOY_STAGING_WORKER_URL", HealthEnv: "DEPLOY_STAGING_WORKER_HEALTH_URL", LegacyHealth: "LEGACY_STAGING_HEALTH_URL"}
	if live.openURL() != "https://live.example" || live.healthURL() != "" {
		t.Fatalf("live picked up staging: %+v", live)
	}
	if staging.openURL() != "https://stage.example" || staging.healthURL() != "https://legacy.example/health" {
		t.Fatal("staging fallback failed")
	}
	t.Setenv("DEPLOY_STAGING_WORKER_HEALTH_URL", "")
	if staging.healthURL() != "" {
		t.Fatal("explicit blank must disable legacy fallback")
	}
}
func TestNestedDeploymentHealth(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing health credential")
		}
		w.Write([]byte(`{"components":{"mongo":{"state":"ready","ms":12.9},"redis":{"state":"warning"},"nats":{"state":"UP","ms":0},"scylla":{"state":"DOWN"}}}`))
	}))
	defer srv.Close()
	t.Setenv("TEST_HEALTH", srv.URL)
	t.Setenv("TEST_TOKEN", "test-token")
	d := deploymentConfig{ID: "api", Label: "API", HealthEnv: "TEST_HEALTH", TokenEnv: "TEST_TOKEN", Dependencies: []dependencyConfig{
		{ID: "mongo", StatusPath: "components.mongo.state", LatencyPath: "components.mongo.ms", States: map[string]string{"ready": "ok"}},
		{ID: "redis", StatusPath: "components.redis.state"},
		{ID: "nats", StatusPath: "components.nats.state", LatencyPath: "components.nats.ms"},
		{ID: "scylla", StatusPath: "components.scylla.state"},
		{ID: "missing", StatusPath: "components.postgres.state"},
	}}
	got := loadDeployment("staging", d, nil)
	if count.Load() != 1 {
		t.Fatal("must fetch shared parent once")
	}
	want := []string{"ok", "minor", "ok", "major", "unknown"}
	for i, c := range got.Dependencies {
		if c.State != want[i] {
			t.Errorf("child %d: %+v", i, c)
		}
	}
	if got.Dependencies[0].LatencyMs != 12 || !got.Dependencies[0].LatencyAvailable || got.Dependencies[1].LatencyAvailable || !got.Dependencies[2].LatencyAvailable {
		t.Fatal("dependency latency invented or zero lost")
	}
	if got.State != "minor" || got.Dependencies[0].StatusLabel != "Backend health" {
		t.Fatalf("parent or source link: %+v", got)
	}
}
func TestHealthFailureAndMissingConfiguration(t *testing.T) {
	for _, body := range []string{`{broken`, `[]`, `null`, `{"mongo":"UP"} trailing`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
			defer srv.Close()
			t.Setenv("TEST_HEALTH", srv.URL)
			got := loadDeployment("live", deploymentConfig{ID: "api", HealthEnv: "TEST_HEALTH", Dependencies: []dependencyConfig{{ID: "mongo", StatusPath: "mongo"}}}, nil)
			if got.State != "unknown" || got.MeasurementSource != "backend-health" || got.Dependencies[0].State != "unknown" || got.Dependencies[0].LatencyAvailable {
				t.Fatalf("failed health: %+v", got)
			}
		})
	}
	got := loadDeployment("live", deploymentConfig{ID: "unconfigured", URLEnv: "MISSING_URL", HealthEnv: "MISSING_HEALTH", Dependencies: []dependencyConfig{{ID: "mongo", StatusPath: "mongo"}}}, nil)
	if got.State != "unknown" || got.LatencyAvailable || got.SignIn != "" || got.Status != "" {
		t.Fatalf("unconfigured: %+v", got)
	}
}
func TestGatusResults(t *testing.T) {
	t.Setenv("TEST_URL", "https://example.com")
	duration := int64(125 * time.Millisecond)
	d := deploymentConfig{ID: "web", URLEnv: "TEST_URL", GatusName: "web", GatusGroup: "Live"}
	awaiting := loadDeployment("live", d, nil)
	if awaiting.Description != "Awaiting first check" || awaiting.MeasuredAt != nil || awaiting.State != "unknown" {
		t.Fatalf("awaiting result: %+v", awaiting)
	}
	g := []gatusStatus{{Name: "web", Group: "Staging", Results: []gatusResult{{Success: false, Timestamp: time.Now()}}}, {Name: "web", Group: "Live", Results: []gatusResult{{Success: true, Timestamp: time.Now(), Duration: &duration}, {Success: false, Timestamp: time.Now().Add(-time.Hour)}}}}
	got := loadDeployment("live", d, g)
	if got.State != "ok" || got.LatencyMs != 125 || !got.Fresh {
		t.Fatalf("newest scheduled result: %+v", got)
	}
	g[1].Results[0].Timestamp = time.Now().Add(-time.Hour)
	got = loadDeployment("live", d, g)
	if got.State != "unknown" || got.Fresh || got.LatencyAvailable {
		t.Fatalf("stale: %+v", got)
	}
	if got.Description != "Stale: scheduled Gatus measurement" {
		t.Fatalf("stale result must be labelled: %+v", got)
	}
	g[1].Results = []gatusResult{{Success: false, Timestamp: time.Now()}}
	got = loadDeployment("live", d, g)
	if got.State != "down" || got.LatencyAvailable {
		t.Fatalf("missing measurement: %+v", got)
	}
}
func TestDeploymentCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.Write([]byte(`[]`)) }))
	defer srv.Close()
	t.Setenv("GATUS_API_URL", srv.URL)
	old := monitoring
	monitoring = monitoringConfig{Environments: []environmentConfig{{ID: "live"}}}
	t.Cleanup(func() { monitoring = old; deploymentBoard.set(nil, time.Time{}) })
	deploymentBoard.set(nil, time.Time{})
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handleDeployments(rec, httptest.NewRequest("GET", "/deployments", nil))
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("cache not reused")
	}
	deploymentBoard.expire(deploymentCacheTTL)
	handleDeployments(httptest.NewRecorder(), httptest.NewRequest("GET", "/deployments", nil))
	deploymentBoard.settle()
	if calls.Load() != 2 {
		t.Fatal("cache did not expire")
	}
}
func TestGatusGeneratedConfig(t *testing.T) {
	old := monitoring
	t.Cleanup(func() { monitoring = old })
	t.Setenv("TEST_URL", "https://private.example/health?a=$value")
	t.Setenv("TEST_TOKEN", "private-token")
	monitoring = monitoringConfig{Environments: []environmentConfig{{ID: "staging", Deployments: []deploymentConfig{{ID: "api", HealthEnv: "TEST_URL", TokenEnv: "TEST_TOKEN", GatusName: "api", GatusGroup: "Staging"}, {ID: "missing"}}}}}
	path := filepath.Join(t.TempDir(), "deployments.yml")
	if err := writeGatusDeployments(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Endpoints []struct {
			Name, Group, URL string
			Headers          map[string]string
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Endpoints) != 1 || doc.Endpoints[0].URL != "https://private.example/health?a=$$value" || doc.Endpoints[0].Headers["Authorization"] != "Bearer ${TEST_TOKEN}" {
		t.Fatalf("runtime Gatus config: %s", raw)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal("runtime URL file must be private")
	}
}

func TestGatusAlertType(t *testing.T) {
	old := monitoring
	t.Cleanup(func() { monitoring = old })
	monitoring = monitoringConfig{Environments: []environmentConfig{{ID: "live", Deployments: []deploymentConfig{{ID: "web", URL: "https://example.com", GatusName: "web", GatusGroup: "Live"}}}}}
	path := filepath.Join(t.TempDir(), "deployments.yml")
	t.Setenv("GATUS_ALERT_TYPE", "")
	if err := writeGatusDeployments(path); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), `"alerts": []`) {
		t.Fatalf("blank GATUS_ALERT_TYPE must turn alerts off: %s", raw)
	}
	os.Unsetenv("GATUS_ALERT_TYPE")
	// Unset falls back to Slack; then an explicit provider.
	for _, c := range [][2]string{{"", "slack"}, {"telegram", "telegram"}} {
		set, want := c[0], c[1]
		if set != "" {
			t.Setenv("GATUS_ALERT_TYPE", set)
		}
		if err := writeGatusDeployments(path); err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Endpoints []struct{ Alerts []struct{ Type string } }
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Endpoints) != 1 || len(doc.Endpoints[0].Alerts) != 1 || doc.Endpoints[0].Alerts[0].Type != want {
			t.Fatalf("GATUS_ALERT_TYPE=%q: %s", set, raw)
		}
	}
}

func TestGatusOwnedInventory(t *testing.T) {
	useMonitoring(t)
	defaults, err := os.ReadFile("../config/defaults.env")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(defaults), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok {
			t.Setenv(key, value)
		}
	}
	path := filepath.Join(t.TempDir(), "checks.json")
	if err := writeGatusDeployments(path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var doc struct {
		Endpoints []struct {
			Name, Group, URL string
			Conditions       []string
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	actual := map[string][]string{}
	for _, endpoint := range doc.Endpoints {
		if endpoint.Group != "Live" && endpoint.Group != "Staging" {
			t.Fatal("external check generated", endpoint)
		}
		actual[endpoint.Group+"/"+endpoint.Name] = endpoint.Conditions
	}
	for _, environment := range monitoring.Environments {
		for _, deployment := range environment.Deployments {
			if deployment.checkURL() == "" {
				continue
			}
			conditions, exists := actual[deployment.GatusGroup+"/"+deployment.GatusName]
			if !exists {
				t.Fatalf("owned deployment missing: %s/%s", environment.ID, deployment.ID)
			}
			for _, condition := range deployment.GatusConditions {
				found := false
				for _, actual := range conditions {
					found = found || actual == condition
				}
				if !found {
					t.Fatalf("backend condition lost: %s", condition)
				}
			}
		}
	}
	base, _ := os.ReadFile("../config/gatus.yml")
	if strings.Contains(string(base), "Providers") || strings.Contains(string(base), "SVC_") || strings.Contains(string(base), "7801") || strings.Contains(string(base), "Dragonfly mirrors") || !strings.Contains(string(base), "endpoints: []") {
		t.Fatal("static Gatus config must add no checks of its own")
	}
}

func TestDeploymentKinds(t *testing.T) {
	useMonitoring(t)
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			want := "website"
			if d.ID == "api" || d.ID == "worker" || d.ID == "ntfy" || d.ID == "nats" {
				want = "backend"
			}
			if d.Kind != want || d.kind() != want {
				t.Fatalf("%s/%s kind = %q, want %q", e.ID, d.ID, d.Kind, want)
			}
		}
	}
	for _, kind := range []string{"", "website", "backend"} {
		got := loadDeployment("live", deploymentConfig{Kind: kind}, nil)
		want := kind
		if want == "" {
			want = "website"
		}
		raw, _ := json.Marshal(got)
		var fields map[string]any
		json.Unmarshal(raw, &fields)
		if fields["kind"] != want {
			t.Fatalf("API classification: %s", raw)
		}
	}
	path := filepath.Join(t.TempDir(), "monitoring.json")
	os.WriteFile(path, []byte(`{"environments":[{"id":"test","deployments":[{"id":"api","kind":"invalid"}]}]}`), 0600)
	if _, err := readMonitoring(path); err == nil {
		t.Fatal("invalid kind accepted")
	}
}

func TestStagingNATSIsolation(t *testing.T) {
	useMonitoring(t)
	t.Setenv("DEPLOY_LIVE_NATS_URL", "https://live.example")
	t.Setenv("DEPLOY_LIVE_NATS_HEALTH_URL", "https://live.example/health")
	t.Setenv("DEPLOY_LIVE_NATS_HEALTH_TOKEN", "live-token")
	t.Setenv("DEPLOY_STAGING_NATS_URL", "")
	t.Setenv("DEPLOY_STAGING_NATS_HEALTH_URL", "")
	var stage deploymentConfig
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			if e.ID == "staging" && d.ID == "nats" {
				stage = d
			}
		}
	}
	if stage.ID == "" || stage.checkURL() != "" || stage.GatusGroup != "Staging" || stage.TokenEnv != "DEPLOY_STAGING_NATS_HEALTH_TOKEN" {
		t.Fatalf("staging NATS inherited Live: %+v", stage)
	}
	got := loadDeployment("staging", stage, nil)
	if got.State != "unknown" || got.MeasurementSource != "unconfigured" || got.MeasuredAt != nil {
		t.Fatalf("unconfigured staging NATS: %+v", got)
	}
	// The shared generator must skip unconfigured staging while retaining Live.
	monitoring.Environments = []environmentConfig{{ID: "staging", Deployments: []deploymentConfig{stage}}}
	path := filepath.Join(t.TempDir(), "deployments.yml")
	if err := writeGatusDeployments(path); err != nil {
		t.Fatal(err)
	}
	var doc struct{ Endpoints []map[string]any }
	raw, _ := os.ReadFile(path)
	json.Unmarshal(raw, &doc)
	if len(doc.Endpoints) != 0 {
		t.Fatal("unconfigured staging generated a check")
	}
	t.Setenv("DEPLOY_STAGING_NATS_HEALTH_URL", "https://stage.example/health")
	t.Setenv("DEPLOY_STAGING_NATS_HEALTH_TOKEN", "stage-token")
	if err := writeGatusDeployments(path); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	json.Unmarshal(raw, &doc)
	if len(doc.Endpoints) != 1 || doc.Endpoints[0]["group"] != "Staging" || doc.Endpoints[0]["url"] != "https://stage.example/health" {
		t.Fatalf("configured staging: %s", raw)
	}
	headers := doc.Endpoints[0]["headers"].(map[string]any)
	if headers["Authorization"] != "Bearer ${DEPLOY_STAGING_NATS_HEALTH_TOKEN}" {
		t.Fatalf("staging token isolation: %s", raw)
	}
}

func TestWebsiteGatusLinks(t *testing.T) {
	for _, test := range []struct{ group, name, want string }{
		{"Live", "example", "live_example"}, {"Staging", "example", "staging_example"},
		{" Live / Ops & QA ", " Web_api.v2, #1+blue ", "live---ops---qa_web-api-v2---1-blue"},
	} {
		if got := gatusEndpointKey(test.group, test.name); got != test.want {
			t.Fatalf("key = %q, want %q", got, test.want)
		}
		d := deploymentConfig{ID: "website", Kind: "website", URL: "https://example.com", GatusName: test.name, GatusGroup: test.group}
		got := loadDeployment("live", d, nil)
		if got.GatusURL != "/gatus/endpoints/"+test.want || got.Status != got.GatusURL || got.SignIn != "https://example.com" {
			t.Fatalf("awaiting links: %+v", got)
		}
		got = loadDeployment("live", d, []gatusStatus{{Name: test.name, Group: test.group, Key: "authoritative-key", Results: []gatusResult{{Success: true, Timestamp: time.Now()}}}})
		if got.GatusURL != "/gatus/endpoints/authoritative-key" || got.Status != got.GatusURL {
			t.Fatalf("returned key ignored: %+v", got)
		}
		d.URL = ""
		got = loadDeployment("live", d, nil)
		if got.GatusURL != "" || got.MeasurementSource != "unconfigured" {
			t.Fatalf("unconfigured measurement implied: %+v", got)
		}
	}
}
