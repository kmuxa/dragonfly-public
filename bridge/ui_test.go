package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustContain(t *testing.T, html string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(html, w) {
			t.Errorf("missing %q in:\n%s", w, html)
		}
	}
}

func TestIconList(t *testing.T) {
	old := favicons
	favicons = newFaviconFinder("")
	favicons.pages["https://shop.example/"] = favicon{Icon: "https://shop.example/icon.svg", At: time.Now()}
	t.Cleanup(func() { favicons = old })
	first := func(list []string) string {
		if len(list) == 0 {
			return ""
		}
		return list[0]
	}
	for name, tc := range map[string]struct {
		list []string
		want string
	}{
		"your own icon wins":       {iconList("di:custom", []string{"postgres"}, "", "https://shop.example/", nil), iconURL("di:custom")},
		"known by image":           {iconList("", []string{"db", "db"}, "docker.io/library/postgres:17@sha256:1", "", []string{"parent"}), iconURL("di:postgresql")},
		"known by id":              {iconList("", []string{"chrome-libs"}, "", "", nil), iconURL("di:google-chrome")},
		"its page's icon":          {iconList("mdi:web", []string{"shop.example"}, "", "https://shop.example/", nil), "https://shop.example/icon.svg"},
		"guessed from the image":   {iconList("", []string{"media"}, "jellyfin/jellyfin:10", "", []string{"parent"}), iconURL("di:jellyfin")},
		"the parent's, after that": {iconList("", []string{"worker"}, "shop-worker:local", "", []string{"parent"})[1:], "parent"},
		"generic, if that is all":  {iconList("mdi:web", []string{"no.dots allowed"}, "", "", nil), iconURL("mdi:web")},
	} {
		if got := first(tc.list); got != tc.want {
			t.Errorf("%s: %v, want %s", name, tc.list, tc.want)
		}
	}
	if list := iconList("", []string{"sync"}, "sha256:6b4fcd6831fb", "", []string{"parent"}); len(list) != 1 || list[0] != "parent" || imageBase("sha256:6b4fcd6831fb") != "image" || imageBase("ghcr.io/a/b:v4@sha256:1") != "b:v4" {
		t.Errorf("an image known only by its id: %v", list)
	}
	if v := newIcon(nil, "élan"); v.Src != "" || v.Letter != "É" {
		t.Fatalf("letter: %+v", v)
	}
	if v := newIcon([]string{iconURL("di:github"), "b", "c"}, "GitHub"); !strings.HasSuffix(v.Dark, "/github-light.svg") || v.Next != "b|c" {
		t.Fatalf("dark version: %+v", v)
	}
}

func TestPageIcon(t *testing.T) {
	for html, want := range map[string]string{
		`<link rel="icon" href="/a.png" sizes="32x32"><link rel=icon href=/b.svg><link rel="apple-touch-icon" href="/c.png">`: "/b.svg",
		`<LINK REL='shortcut icon' HREF='/a.ico'><link rel="apple-touch-icon" href="/c.png">`:                                 "/c.png",
		`<link rel="icon" sizes="512x512" href="/big.png?v=1&amp;x=2"><link rel="apple-touch-icon" href="/c.png">`:            "/big.png?v=1&x=2",
		`<link rel="stylesheet" href="/x.css"><link rel="icon" href="data:,">`:                                                "",
	} {
		if got := pageIcon(html); got != want {
			t.Errorf("%s: %q, want %q", html, got, want)
		}
	}
}

// Your sites are asked once a day at most, whatever they answer, also across restarts.
func TestFaviconsAskOnceADay(t *testing.T) {
	var asked atomic.Int32
	status := atomic.Int32{}
	status.Store(http.StatusForbidden)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`<link rel="icon" href="./favicon.png">`))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "icons.json")
	f := newFaviconFinder(path)
	page := "https://shop.example.ts.net:6894"
	wanted := map[string]string{page: server.URL + "/"}
	for i := 0; i < 10; i++ {
		f.look(t.Context(), wanted)
		f = newFaviconFinder(path)
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("asked %d times after a refusal", n)
	}
	f.pages[page] = favicon{At: time.Now().Add(-faviconEvery)}
	f.client = server.Client()
	status.Store(http.StatusOK)
	f.look(t.Context(), wanted)
	if got := f.icon(page); got != page+"/favicon.png" || asked.Load() != 2 {
		t.Fatalf("the icon at its public address: %q after %d", got, asked.Load())
	}
}

func TestSpark(t *testing.T) {
	if got := string(spark([]float64{1}, "cpu", 0)); !strings.Contains(got, "df-spark-empty") {
		t.Fatal(got)
	}
	got := string(spark([]float64{0, 5, 10}, `"><script>`, 10))
	mustContain(t, got, `data-values="0,5,10"`, `points="0.0,28.5 60.0,`, "&lt;script&gt;")
	if strings.Contains(got, "<script>") || strings.Contains(got, "NaN") {
		t.Fatal(got)
	}
	if strings.Contains(string(spark([]float64{0, 0}, "cpu", 0)), "NaN") {
		t.Fatal("no use at all still draws")
	}
}

func devFixture() (devResponse, *serverSnapshot) {
	started := time.Now().Add(-6 * 24 * time.Hour)
	services := []serverService{
		{ID: "shop", Label: "shop", Group: "envy", Name: `<b>Shop</b>`, Description: "Sells \"things\"", URL: "https://shop.example", Container: "shop-web-1", State: "running", Project: "shop", Compose: "web", Image: "shop:local", Check: "HTTP", HealthURL: "http://shop/", Manifest: true},
		{ID: "db", Label: "db", Group: "envy", Container: "shop-db-1", State: "running", Project: "shop", Compose: "db", Image: "postgres:17", Check: "container"},
		{ID: "bot", Label: "bot", Group: "envy", Unit: "user:bot.service", Check: "host", Manifest: true},
		{ID: "libs", Label: "libs", Group: "envy", Manifest: true, Version: "1.2"},
	}
	snap := &serverSnapshot{Services: services, Containers: map[string]discoveredContainer{}, Facts: &hostFacts{Services: map[string]hostFact{"bot": {Unit: "active", Memory: 161 << 20, MemoryMax: 2 << 30, Tasks: 24, Since: started.Format(time.RFC3339)}, "libs": {Size: 424 << 20}}}}
	env := loadOthers(nil, snap)
	for i := range env.Services {
		s := &env.Services[i]
		s.State = "ok"
		switch s.serviceID {
		case "shop":
			s.LatencyMs, s.LatencyAvailable = 4, true
			s.Control = &rowControl{Kind: "container", Action: "/api/containers/shop-web-1", containerRow: containerRow{Name: "shop-web-1", Image: "shop:local", Digest: "679b4fc10f12abcdef", State: "running", Running: true, Measured: true, MemUsed: 80 << 20, MemLimit: 512 << 20, CPUPercent: 1, LogsURL: "/logs/container/1", StartedAt: &started}}
		case "db":
			s.Control = &rowControl{Kind: "container", Action: "/api/containers/shop-db-1", containerRow: containerRow{Name: "shop-db-1", Image: "postgres:17", State: "running", Running: true, Measured: true, MemUsed: 131 << 20}}
		case "bot":
			c := &rowControl{Kind: "service", Action: "/api/services/bot", containerRow: containerRow{Name: "bot", State: "active", Running: true}}
			c.nativeUsage(snap.Facts.Services["bot"])
			s.Control = c
		}
	}
	return devResponse{Environment: env, Control: true, MetricsURL: "https://beszel.example", Disk: &diskUsage{}}, snap
}

func TestDevCards(t *testing.T) {
	resp, snap := devFixture()
	v := devView(resp, snap, nil)
	if len(v.Groups) != 1 || len(v.Groups[0].Cards) != 2 || len(v.Groups[0].Small) != 1 {
		t.Fatalf("one card per app: %+v", v.Groups)
	}
	cards := map[string]cardView{}
	for _, c := range append(v.Groups[0].Cards, v.Groups[0].Small...) {
		cards[c.Name] = c
	}
	shop := cards["<b>Shop</b>"]
	if len(shop.Parts) != 2 || shop.PartsLabel != "2 parts · all fine" || shop.Digest != "679b4fc10f12" || shop.Actions.Stop != "/api/apps/shop/stop" || shop.Actions.Confirm != 2 || shop.Figures[1].Value != "4" {
		t.Fatalf("shop: %+v", shop)
	}
	bot := cards["Bot"]
	if bot.Usage == nil || bot.Usage.RAM.Value != "161" || bot.Usage.Cap != "of 2.0 GiB" || bot.Figures[0].Value != "6d" || bot.Actions.Stop != "/api/services/bot/stop" || bot.Actions.Metrics != "" {
		t.Fatalf("a native service shows what it uses: %+v %+v", bot, bot.Usage)
	}
	if libs := cards["Libs"]; libs.Pills[0].Text != "Installed" || libs.Figures[0].Value != "424" || libs.Digest != "1.2" || libs.Usage != nil {
		t.Fatalf("installed files: %+v", libs)
	}
	html := renderUI("apps", v)
	mustContain(t, html, `data-name="&lt;b&gt;Shop&lt;/b&gt;"`, `data-df-confirm="Stop all 2?"`, `action="/api/containers/shop-db-1/stop"`, `title="679b4fc10f12abcdef">679b4fc10f12<`,
		`href="https://beszel.example"`, `href="/logs/container/1"`, "3 of 3 apps fine", "Free up space", "up 6 days")
	if strings.Contains(html, "<b>Shop") || strings.Contains(html, "couldn&#39;t be drawn") || strings.Contains(html, "ZgotmplZ") {
		t.Fatal(html)
	}

	// Something wrong shows on the card and at the top, with a way to it.
	for i := range resp.Environment.Services {
		s := &resp.Environment.Services[i]
		if s.serviceID == "db" {
			s.Control.Running, s.Control.State = false, "exited"
		}
		if s.serviceID == "bot" {
			s.State = "down"
		}
	}
	v = devView(resp, snap, nil)
	html = renderUI("apps", v)
	mustContain(t, html, "1 of 3 apps fine", "db needs a look", "Partly up", "Bot: its check fails", `href="#df-service-others-`, "2 parts · 1 running", `action="/api/containers/shop-db-1/start"`)
	if !strings.Contains(html, "<details class=\"df-parts\" data-keep=\"df-service-others-") || !strings.Contains(html, " open>") {
		t.Fatal("the parts unfold when one needs a look")
	}
}

func TestRelatedServicesShareAnIcon(t *testing.T) {
	old := favicons
	favicons = newFaviconFinder("")
	favicons.pages["https://dev.example/"] = favicon{Icon: "https://dev.example/icon.svg", At: time.Now()}
	t.Cleanup(func() { favicons = old })
	services := []serverService{
		{ID: "shop-dev", Label: "shop-dev", Group: "envy", URL: "https://dev.example/", Manifest: true},
		{ID: "app", Label: "app", Group: "envy", Container: "shop-app-app-1", State: "running", Project: "shop-app", Compose: "app", Image: "shop-app:local"},
		{ID: "other", Label: "other", Group: "envy", Manifest: true},
	}
	snap := &serverSnapshot{Services: services}
	for _, c := range devView(devResponse{Environment: loadOthers(nil, snap)}, snap, nil).Groups[0].Small {
		if got := strings.Contains(c.Icon.Src+"|"+c.Icon.Next, "https://dev.example/icon.svg"); got != (c.Name != "Other") {
			t.Errorf("%s: %+v", c.Name, c.Icon)
		}
	}
}

func TestProtectedAppHasNoButtons(t *testing.T) {
	resp, snap := devFixture()
	for i := range resp.Environment.Services {
		if c := resp.Environment.Services[i].Control; c != nil {
			c.Protected = true
		}
	}
	html := renderUI("apps", devView(resp, snap, nil))
	mustContain(t, html, "Protected", "Can't be stopped here")
	if strings.Contains(html, "/stop") || strings.Contains(html, "/restart") {
		t.Fatal(html)
	}
}

func TestSiteCards(t *testing.T) {
	at := time.Now()
	ok := serviceStatus{State: "ok", MeasurementSource: "gatus", MeasuredAt: &at, Fresh: true, LatencyMs: 17, LatencyAvailable: true, SignIn: "https://a.example", Status: "/gatus/endpoints/live_a"}
	site := func(name, kind string, s serviceStatus) deploymentStatus {
		s.Name, s.Label = name, name
		return deploymentStatus{serviceStatus: s, Kind: kind, Environment: "live", Checks: []bool{true, false, true}}
	}
	down := ok
	down.State, down.Description = "down", "Scheduled HTTP check failed"
	api := site("api", "backend", ok)
	api.Featured = true
	api.Dependencies = []serviceStatus{{Name: "mongo", Label: "MongoDB", State: "major", MeasurementSource: "backend-health", MeasuredAt: &at, Fresh: true}}
	env := deploymentEnvironment{ID: "live", Label: "Live", Services: []deploymentStatus{site("b.example", "website", down), api, site("Zeta", "website", ok), site("a.example", "website", ok),
		site("ntfy.dev", "backend", serviceStatus{MeasurementSource: "unconfigured", Description: "Unconfigured: set X"})}}
	sortDeployments(env.Services)
	html := renderUI("apps", siteView(env))
	mustContain(t, html, "Websites", "Standalone", `id="df-service-live-api-mongo"`, `data-context="Apps · Live · api dependencies"`, "Unconfigured: set X", "Not set up", "3 up", "1 down", `17<small> ms`, "df-down")
	if a, b, z := strings.Index(html, `data-name="a.example"`), strings.Index(html, `data-name="b.example"`), strings.Index(html, `data-name="Zeta"`); !(a >= 0 && a < b && b < z) {
		t.Fatalf("A to Z: %d %d %d", a, b, z)
	}
}

func TestPlatformTiles(t *testing.T) {
	at := time.Now()
	v := platforms([]serviceStatus{
		{Name: "GH", Label: "GitHub", Category: "Hosting", State: "minor", Description: "Partial outage", MeasuredAt: &at, Fresh: true, LatencyAvailable: true, LatencyMs: 395, SignIn: "https://github.com", Status: "https://www.githubstatus.com", MeasurementSource: "statuspage"},
		{Name: "X", Label: "X", Category: "Hosting", State: "ok", MeasuredAt: &at, Fresh: true, MeasurementSource: "http-reachability"},
		{Name: "Y", Label: "Y", Category: "Money", State: "unknown", MeasuredAt: &at, Fresh: true, LatencyAvailable: true, MeasurementSource: "http-reachability"},
	})
	if len(v.Groups) != 2 || v.Groups[0].Span != 2 || v.Groups[1].Tiles[0].State != "Reachable, health unknown" || v.Groups[0].Tiles[1].State != "Reachable" {
		t.Fatalf("%+v", v.Groups)
	}
	html := renderUI("platforms", v)
	mustContain(t, html, `id="df-provider-GH"`, "Partial outage", "1 degraded", "--n: 2", `href="https://www.githubstatus.com"`)
	if strings.Contains(html, "ZgotmplZ") {
		t.Fatal(html)
	}
}

func TestHero(t *testing.T) {
	t.Setenv("HOME_CLOCKS", "Europe/London=London, Mars/Base=Mars, America/New_York")
	t.Setenv("ICS_MINE", "")
	w := httptest.NewRecorder()
	handleHero(w, httptest.NewRequest("GET", "/ui/hero", nil))
	if w.Header().Get("Widget-Content-Type") != "html" || w.Header().Get("Widget-Content-Frameless") != "true" {
		t.Fatalf("headers: %v", w.Header())
	}
	mustContain(t, w.Body.String(), "data-df-hero", "Good ", `data-df-zone="Europe/London"`, "New York")
	if strings.Contains(w.Body.String(), "Mars") {
		t.Fatal("an unknown zone is left out")
	}
}

func TestWhyACheckFailed(t *testing.T) {
	for want, r := range map[string]gatusResult{
		"address not found":  {Errors: []string{`Get "https://x": dial tcp: lookup x on 127.0.0.11:53: no such host`}},
		"no answer in time":  {Errors: []string{`context deadline exceeded (Client.Timeout exceeded)`}},
		"connection refused": {Errors: []string{"dial tcp 1.2.3.4:80: connect: connection refused"}},
		"HTTP 403":           {Status: 403},
		"":                   {Status: 200, Errors: []string{"something new"}},
	} {
		if got := r.reason(); got != want {
			t.Errorf("%+v: %q, want %q", r, got, want)
		}
	}
	s := serviceStatus{}
	applyGatusResult(&s, gatusStatus{Results: []gatusResult{{Status: 503, Timestamp: time.Now()}}}, "container")
	if s.State != "down" || s.Reason != "" {
		t.Fatalf("the bridge's own probe is no web page: %+v", s)
	}
}
