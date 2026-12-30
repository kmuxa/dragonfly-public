package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAdapterFixtures(t *testing.T) {
	raw, err := os.ReadFile("testdata/providers/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Adapter, Name, Want, Body, Product string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	checked := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	for _, fixture := range cases {
		t.Run(fixture.Adapter+"/"+fixture.Name, func(t *testing.T) {
			var result providerEvidence
			var err error
			switch fixture.Adapter {
			case "redis":
				result, err = parseRedis([]byte(fixture.Body), checked)
			case "firebase":
				result, err = parseFirebase([]byte(fixture.Body), fixture.Product, checked)
			default:
				result, err = parseProviderHTML([]byte(fixture.Body), fixture.Adapter)
			}
			if fixture.Want == "unknown" {
				if err == nil {
					t.Fatalf("unsupported evidence accepted: %+v", result)
				}
				return
			}
			if err != nil || result.state != fixture.Want || result.description == "" {
				t.Fatalf("got %+v, %v; want %s", result, err, fixture.Want)
			}
		})
	}
}

func TestRedisLargePayloadAndProviderLimit(t *testing.T) {
	for _, size := range []int{(2 << 20) + 1024, providerBodyLimit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			body := `{"components":[{"name":"Console"}],"conditions":{"Operational":"OPERATIONAL"},"incidents":[],"padding":"` + strings.Repeat("x", size) + `"}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer server.Close()
			t.Setenv("SVC_REDIS_STATUS_API", server.URL)
			useMonitoring(t)
			got := probe("REDIS")
			if size < providerBodyLimit {
				if got.State != "ok" || !got.Fresh || got.MeasurementURL != server.URL {
					t.Fatalf("large Redis response: %+v", got)
				}
			} else if got.State != "unknown" || !strings.Contains(got.Description, "8 MiB") {
				t.Fatalf("limit: %+v", got)
			}
		})
	}
}

func TestAstraFallbackOrder(t *testing.T) {
	for _, succeeds := range []string{"/override", "/api/v2/summary.json", "/"} {
		t.Run(succeeds, func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path != succeeds {
					http.Error(w, "unavailable", 503)
					return
				}
				if succeeds == "/" {
					fmt.Fprint(w, `<div class="page-status status-none"><h2>All Systems Operational</h2></div>`)
				} else {
					fmt.Fprint(w, `{"status":{"indicator":"none","description":"Operational"}}`)
				}
			}))
			defer server.Close()
			useMonitoring(t)
			t.Setenv("SVC_ASTRA_STATUS_URL", server.URL)
			t.Setenv("SVC_ASTRA_STATUS_API", server.URL+"/override")
			got := probe("ASTRA")
			want := []string{"/override"}
			if succeeds != "/override" {
				want = append(want, "/api/v2/summary.json")
			}
			if succeeds == "/" {
				want = append(want, "/")
			}
			if !reflect.DeepEqual(paths, want) || got.State != "ok" || got.MeasurementURL != server.URL+strings.TrimSuffix(succeeds, "/") {
				t.Fatalf("order/source: %v %+v", paths, got)
			}
			if len(want) > 1 && !strings.Contains(got.Description, "HTTP 503") {
				t.Fatal("fallback lost failure diagnostics")
			}
		})
	}
}

func TestAdaptersUnavailable(t *testing.T) {
	useMonitoring(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unavailable", 503) }))
	defer server.Close()
	for _, id := range []string{"REDIS", "FIREBASE", "FCM", "ASTRA", "AZURE", "FILEN", "BITWARDEN", "ZOHO"} {
		t.Setenv("SVC_"+id+"_STATUS_URL", server.URL)
		got := probe(id)
		if got.State != "unknown" || got.MeasuredAt == nil || !strings.Contains(got.Description, "HTTP 503") {
			t.Fatalf("%s: %+v", id, got)
		}
	}
}

func TestSharedProviderSourceAndCache(t *testing.T) {
	old := monitoring
	monitoring = monitoringConfig{Providers: []providerConfig{{ID: "FIREBASE", Adapter: "firebase"}, {ID: "FCM", Adapter: "firebase", Product: "fcm"}}}
	t.Cleanup(func() { monitoring = old; statusBoard.set(nil, time.Time{}) })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `[{"begin":"2026-01-01T00:00:00Z","service_key":"hosting","status_impact":"SERVICE_DISRUPTION","external_desc":"Hosting incident"}]`)
	}))
	defer server.Close()
	t.Setenv("SVC_FIREBASE_STATUS_URL", server.URL)
	t.Setenv("SVC_FCM_STATUS_URL", server.URL+"/cloud-messaging/")
	// The internal endpoint must work even when the dashboard omits this provider.
	t.Setenv("STATUS_BOARD", "FIREBASE")
	statusBoard.set(nil, time.Time{})
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handleStatus(rec, httptest.NewRequest("GET", "/status", nil))
		var board struct{ Services []serviceStatus }
		json.Unmarshal(rec.Body.Bytes(), &board)
		if len(board.Services) != 1 || board.Services[0].State != "minor" {
			t.Fatalf("aggregate: %s", rec.Body.String())
		}
		req := httptest.NewRequest("GET", "/status/providers/FCM", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		rec = httptest.NewRecorder()
		handleProviderStatus(rec, req)
		var status serviceStatus
		json.Unmarshal(rec.Body.Bytes(), &status)
		if rec.Code != 200 || status.State != "ok" || !status.Fresh {
			t.Fatalf("product route: %s", rec.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("shared source fetched %d times", calls.Load())
	}
	statusBoard.expire(statusCacheTTL)
	handleStatus(httptest.NewRecorder(), httptest.NewRequest("GET", "/status", nil))
	statusBoard.settle()
	if calls.Load() != 2 {
		t.Fatal("cache did not refresh")
	}
	stale := time.Now().Add(-statusCacheTTL - time.Second)
	statusBoard.value[1].MeasuredAt = &stale
	req := httptest.NewRequest("GET", "/status/providers/FCM", nil)
	req.RemoteAddr = "[::1]:1234"
	rec := httptest.NewRecorder()
	handleProviderStatus(rec, req)
	var status serviceStatus
	json.Unmarshal(rec.Body.Bytes(), &status)
	if status.Fresh {
		t.Fatal("stale provider passed freshness check")
	}
	for _, addr := range []string{"198.51.100.1:1234", "not-an-address"} {
		req.RemoteAddr = addr
		rec = httptest.NewRecorder()
		handleProviderStatus(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("public provider route allowed: %s", addr)
		}
	}
	req.RemoteAddr = "127.0.0.1:1234"
	req.URL.Path = "/status/providers/ABSENT"
	rec = httptest.NewRecorder()
	handleProviderStatus(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatal("unknown provider accepted")
	}
}

func TestProviderConcurrencyAndClientIsolation(t *testing.T) {
	var active, peak atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			previous := peak.Load()
			if n <= previous || peak.CompareAndSwap(previous, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		fmt.Fprint(w, `{"status":{"indicator":"none"}}`)
	}))
	defer server.Close()
	names := []string{}
	for i := 0; i < 13; i++ {
		name := fmt.Sprintf("CONCURRENCY%d", i)
		names = append(names, name)
		t.Setenv("SVC_"+name+"_STATUS_API", server.URL+"/"+name)
	}
	old := monitoringClient
	monitoringClient = &http.Client{Timeout: time.Millisecond}
	t.Cleanup(func() { monitoringClient = old })
	for _, status := range probeAll(names) {
		if status.State != "ok" {
			t.Fatalf("provider used backend client: %+v", status)
		}
	}
	if peak.Load() > 4 || peak.Load() < 2 {
		t.Fatalf("provider concurrency %d", peak.Load())
	}
	var out any
	if fetchJSON(server.URL, "", &out) == nil {
		t.Fatal("backend client timeout changed")
	}
}

func TestRegionalZohoAndAzureRSS(t *testing.T) {
	useMonitoring(t)
	var requestsMu sync.Mutex
	paths := []string{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsMu.Lock()
		paths = append(paths, r.URL.Path)
		requestsMu.Unlock()
		switch r.URL.Path {
		case "/zoho":
			http.Redirect(w, r, "/eu/", 302)
		case "/eu/":
			fmt.Fprint(w, `<div class="non-group" data-id="s_1" aria-label="Zoho Mail"><span class="status-icon icon-status-operational"></span></div><div class="non-group" data-id="s_2" aria-label="Zoho CRM"><span class="status-icon icon-status-outage"></span></div>`)
		case "/azure":
			fmt.Fprintf(w, `<a class="rss-button-attributes" href="%s/feed">RSS</a><table data-zone-name="current-impact"><tr class="current-incident"><td class="bg-red">Network outage</td></tr></table>`, server.URL)
		case "/feed":
			fmt.Fprintf(w, `<rss><channel><item><title>Current incident details</title><pubDate>%s</pubDate></item></channel></rss>`, time.Now().Add(-time.Minute).Format(time.RFC1123Z))
		}
	}))
	defer server.Close()
	t.Setenv("SVC_ZOHO_STATUS_URL", server.URL+"/zoho")
	got := probe("ZOHO")
	if got.State != "ok" || got.MeasurementURL != server.URL+"/eu/" {
		t.Fatalf("regional Mail: %+v", got)
	}
	t.Setenv("SVC_AZURE_STATUS_URL", server.URL+"/azure")
	got = probe("AZURE")
	if got.State != "major" || !strings.Contains(got.Description, "RSS: Current incident details") {
		t.Fatalf("Azure details: %+v", got)
	}
}

// Opt-in live smoke check: the ordinary suite is entirely fixture-based.
func TestLiveProviderAdapters(t *testing.T) {
	if os.Getenv("DRAGONFLY_LIVE_STATUS") != "1" {
		t.Skip("opt-in public network smoke check")
	}
	useMonitoring(t)
	raw, err := os.ReadFile("../config/defaults.env")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.HasPrefix(key, "SVC_") {
			t.Setenv(key, value)
		}
	}
	statuses := probeAll([]string{"REDIS", "AZURE", "FIREBASE", "FCM", "ASTRA", "FILEN", "BITWARDEN", "ZOHO"})
	for _, status := range statuses {
		t.Logf("%s: %s; %s; %s; checked %v", status.Name, status.State, status.MeasurementURL, status.Description, status.MeasuredAt)
		if status.State == "unknown" {
			t.Errorf("%s adapter lacks current evidence", status.Name)
		}
	}
}

func TestProviderTimeoutDiagnostics(t *testing.T) {
	old := providerClient
	providerClient = &http.Client{Timeout: time.Millisecond}
	t.Cleanup(func() { providerClient = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, `{"status":{"indicator":"none"}}`)
	}))
	defer server.Close()
	t.Setenv("SVC_TIMEOUT_STATUS_API", server.URL+"?token=do-not-expose")
	got := probe("TIMEOUT")
	if got.State != "unknown" || got.MeasuredAt == nil || !got.Fresh || got.LatencyAvailable || !strings.Contains(got.Description, "timed out") || strings.Contains(got.Description, "do-not-expose") || strings.Contains(got.MeasurementURL, "token") {
		t.Fatalf("timeout diagnostics: %+v", got)
	}
}

func TestAstraRootAPIOverride(t *testing.T) {
	useMonitoring(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":{"indicator":"none","description":"Operational"}}`)
	}))
	defer server.Close()
	t.Setenv("SVC_ASTRA_STATUS_URL", server.URL)
	t.Setenv("SVC_ASTRA_STATUS_API", server.URL)
	if got := probe("ASTRA"); got.State != "ok" || strings.Contains(got.Description, "fallback") {
		t.Fatalf("root API override: %+v", got)
	}
}
