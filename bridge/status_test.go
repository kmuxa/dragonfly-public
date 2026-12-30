package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStatusBoard(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/sp/api/v2/status.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":{"indicator":"minor","description":"Partial outage"}}`))
	})
	mux.HandleFunc("/hund/summary.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"page":{"status":"UP"}}`))
	})
	mux.HandleFunc("/slack", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"active","active_incidents":[{"title":"x"}]}`))
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/broken", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	t.Setenv("STATUS_BOARD", "SP, HUND,PLAIN,BROKEN,EMPTY,SLACK")
	t.Setenv("SVC_SLACK_STATUS_API", srv.URL+"/slack")
	t.Setenv("SVC_SP_STATUS_URL", srv.URL+"/sp")
	t.Setenv("SVC_SP_URL", "https://sp.example/login")
	t.Setenv("SVC_SP_ICON", "si:sp")
	t.Setenv("SVC_SP_LABEL", "Status Page Co")
	t.Setenv("SVC_HUND_STATUS_URL", srv.URL+"/hund")
	t.Setenv("SVC_PLAIN_URL", srv.URL+"/plain")
	t.Setenv("SVC_BROKEN_STATUS_URL", srv.URL+"/broken")
	statusBoard.set(nil, time.Time{})

	rec := httptest.NewRecorder()
	handleStatus(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var body struct{ Services []serviceStatus }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	want := map[string][2]string{ // name → state, description
		"SP":     {"minor", "Partial outage"},
		"HUND":   {"ok", "Up"},
		"PLAIN":  {"unknown", "HTTP reachability: HTTP 403 Forbidden; service health unknown"},
		"BROKEN": {"unknown", "HTTP reachability: HTTP 502 Bad Gateway; service health unknown"},
		"EMPTY":  {"unknown", "no URL configured"},
		"SLACK":  {"minor", "Active"},
	}
	if len(body.Services) != len(want) {
		t.Fatalf("got %d rows, want %d", len(body.Services), len(want))
	}
	for _, s := range body.Services {
		w := want[s.Name]
		if s.State != w[0] || s.Description != w[1] {
			t.Errorf("%s: got %s/%q, want %s/%q", s.Name, s.State, s.Description, w[0], w[1])
		}
	}
	byName := map[string]serviceStatus{}
	var labels []string
	for _, s := range body.Services {
		byName[s.Name] = s
		labels = append(labels, s.Label)
	}
	// Platforms lists providers A to Z within their category, whatever STATUS_BOARD's order.
	if strings.Join(labels, ",") != "Broken,Empty,Hund,Plain,Slack,Status Page Co" {
		t.Errorf("order: %v", labels)
	}
	sp := byName["SP"]
	if sp.Label != "Status Page Co" || sp.SignIn != "https://sp.example/login" ||
		sp.IconURL != "https://cdn.jsdelivr.net/npm/simple-icons@latest/icons/sp.svg" {
		t.Errorf("SP row fields wrong: %+v", sp)
	}
	if byName["HUND"].Label != "Hund" {
		t.Errorf("default label: got %q", byName["HUND"].Label)
	}
}

func TestProviderFixtures(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/status-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) < 10 {
		t.Fatal("missing provider fixtures")
	}
	for _, path := range fixtures {
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			state, _, source := parseProviderStatus(doc)
			indicator := doc["status"].(map[string]any)["indicator"]
			want := map[string]string{"none": "ok", "minor": "minor", "major": "major"}[indicator.(string)]
			if source != "statuspage" || state != want {
				t.Fatalf("%s: %s/%s", path, state, source)
			}
		})
	}
	for _, raw := range []string{`{"status":"mystery"}`, `{"page":{"status":"mystery"}}`, `{"status":{"indicator":"mystery"}}`, `{"status":{"indicator":"none"},"unexpected":true}`} {
		var doc map[string]any
		json.Unmarshal([]byte(raw), &doc)
		state, _, source := parseProviderStatus(doc)
		if strings.Contains(raw, "mystery") && (state != "unknown" || source != "") {
			t.Fatal("unsupported status accepted")
		}
	}
}
func TestProviderCacheAndReachability(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"status":{"indicator":"none","description":"Operational"}}`))
	}))
	defer srv.Close()
	t.Setenv("STATUS_BOARD", "TEST")
	t.Setenv("SVC_TEST_STATUS_API", srv.URL)
	statusBoard.set(nil, time.Time{})
	t.Cleanup(func() { statusBoard.set(nil, time.Time{}) })
	for i := 0; i < 2; i++ {
		handleStatus(httptest.NewRecorder(), httptest.NewRequest("GET", "/status", nil))
	}
	if calls.Load() != 1 {
		t.Fatal("provider cache not reused")
	}
	statusBoard.expire(statusCacheTTL)
	handleStatus(httptest.NewRecorder(), httptest.NewRequest("GET", "/status", nil))
	statusBoard.settle()
	if calls.Load() != 2 {
		t.Fatal("provider cache did not expire")
	}
	s := serviceStatus{Status: srv.URL}
	probeReachable(&s, srv.URL)
	if s.State != "unknown" || s.MeasurementSource != "http-reachability" || !s.LatencyAvailable {
		t.Fatalf("website treated as service health: %+v", s)
	}
}
func TestMonitoringTimeoutAndMalformed(t *testing.T) {
	old := monitoringClient
	monitoringClient = &http.Client{Timeout: 10 * time.Millisecond}
	t.Cleanup(func() { monitoringClient = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(50 * time.Millisecond)
		}
		w.Write([]byte(`{not json`))
	}))
	defer srv.Close()
	for _, path := range []string{"/slow", "/bad"} {
		t.Setenv("SVC_TEST_STATUS_API", srv.URL+path)
		got := probe("TEST")
		if got.State != "unknown" || got.LatencyAvailable {
			t.Fatalf("failed provider response: %+v", got)
		}
		t.Setenv("TEST_HEALTH", srv.URL+path)
		d := loadDeployment("live", deploymentConfig{HealthEnv: "TEST_HEALTH", Dependencies: []dependencyConfig{{ID: "mongo", StatusPath: "mongo"}}}, nil)
		if d.Dependencies[0].State != "unknown" || d.Dependencies[0].LatencyAvailable {
			t.Fatalf("failed dependency: %+v", d)
		}
	}
}

func TestNewsOnlyProvidersExcludedFromStatus(t *testing.T) {
	useMonitoring(t)
	// A selected hidden provider must never initiate a probe.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"status":{"indicator":"none"}}`))
	}))
	defer srv.Close()
	for _, p := range monitoring.Providers {
		t.Setenv("SVC_"+p.ID+"_URL", "")
		t.Setenv("SVC_"+p.ID+"_STATUS_URL", "")
		t.Setenv("SVC_"+p.ID+"_STATUS_API", "")
		if p.NewsOnly {
			t.Setenv("SVC_"+p.ID+"_STATUS_API", srv.URL)
		}
	}
	t.Setenv("STATUS_BOARD", "")
	os.Unsetenv("STATUS_BOARD")
	t.Cleanup(func() { statusBoard.set(nil, time.Time{}) })
	for _, selection := range []string{"", "WISE,GMAIL,gmail"} {
		if selection != "" {
			t.Setenv("STATUS_BOARD", selection)
		}
		statusBoard.set(nil, time.Time{})
		rec := httptest.NewRecorder()
		handleStatus(rec, httptest.NewRequest("GET", "/status", nil))
		var body struct{ Services []serviceStatus }
		json.Unmarshal(rec.Body.Bytes(), &body)
		want := 25
		if selection != "" {
			want = 1
		}
		if len(body.Services) != want {
			t.Fatalf("selection %q: %s", selection, rec.Body.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatal("newsOnly provider was probed")
	}
}
