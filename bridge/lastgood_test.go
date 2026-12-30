package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func (c *lastGood[T]) set(value T, at time.Time) {
	c.settle()
	c.mu.Lock()
	c.value, c.at = value, at
	c.mu.Unlock()
}
func (c *lastGood[T]) expire(ttl time.Duration) {
	c.mu.Lock()
	c.at = time.Now().Add(-ttl)
	c.mu.Unlock()
}

// settle waits for the running refresh, if any.
func (c *lastGood[T]) settle() {
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run != nil {
		<-run
	}
}

func TestLastGoodNeverHoldsUpAPage(t *testing.T) {
	var c lastGood[int]
	var loads atomic.Int32
	gate := make(chan struct{})
	load := func() int { n := loads.Add(1); <-gate; return int(n) }

	// Nothing known yet: waits, but no longer than asked.
	start := time.Now()
	if v, at, refreshing := c.get(time.Hour, 20*time.Millisecond, 0, load); v != 0 || !at.IsZero() || !refreshing {
		t.Fatalf("before the first value: %v %v %v", v, at, refreshing)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("waited past its limit")
	}
	// Everyone who asks meanwhile shares that one refresh.
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); c.get(time.Hour, time.Millisecond, 0, load) }()
	}
	wg.Wait()
	gate <- struct{}{}
	c.settle()
	if v, _, refreshing := c.get(time.Hour, time.Second, 0, load); v != 1 || refreshing || loads.Load() != 1 {
		t.Fatalf("first value: %v %v, %d loads", v, refreshing, loads.Load())
	}
	// Too old: the last value at once, the next one behind it.
	c.expire(time.Hour)
	if v, at, refreshing := c.get(time.Hour, time.Hour, 0, load); v != 1 || at.IsZero() || !refreshing {
		t.Fatalf("stale: %v %v", v, refreshing)
	}
	go func() { gate <- struct{}{} }()
	if v, _, _ := c.get(time.Hour, 0, time.Minute, load); v != 2 || loads.Load() != 2 {
		t.Fatalf("a caller that waits gets the new value: %v, %d loads", v, loads.Load())
	}
}

// Opening Platforms again and again, also while it is being measured, asks a
// provider once; one that refused is then left alone by the guard.
func TestPlatformsContactsStayFew(t *testing.T) {
	old := monitoring
	monitoring = monitoringConfig{Providers: []providerConfig{{ID: "SLOW", Label: "Slow", Category: "Test", StatusFormat: "statuspage"}}}
	var calls atomic.Int32
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			<-gate
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `{"status":{"indicator":"none","description":"Fine"}}`)
	}))
	defer srv.Close()
	t.Cleanup(func() { statusBoard.settle(); monitoring = old; statusBoard.set(nil, time.Time{}) })
	t.Setenv("STATUS_BOARD", "SLOW")
	t.Setenv("SVC_SLOW_STATUS_API", srv.URL)
	statusBoard.set(nil, time.Time{})
	open := func() string {
		rec := httptest.NewRecorder()
		start := time.Now()
		handlePlatforms(rec, httptest.NewRequest("GET", "/ui/platforms", nil))
		if time.Since(start) > 2*time.Second {
			t.Fatal("the page waited for a provider")
		}
		return rec.Body.String()
	}
	if page := open(); !strings.Contains(page, "All good") || strings.Contains(page, "data-df-refreshing") {
		t.Fatalf("first view: %s", page)
	}
	statusBoard.expire(statusCacheTTL)
	for range 5 {
		if page := open(); !strings.Contains(page, "Slow") || !strings.Contains(page, "data-df-refreshing") {
			t.Fatalf("while measuring: %s", page)
		}
	}
	close(gate)
	statusBoard.settle()
	if calls.Load() != 2 {
		t.Fatalf("one refresh for all views, got %d contacts", calls.Load())
	}
	for range 3 {
		statusBoard.expire(statusCacheTTL)
		open()
		statusBoard.settle()
	}
	if calls.Load() != 2 {
		t.Fatalf("a refusal is never retried: %d contacts", calls.Load())
	}
}

func TestPlatformsBeforeTheFirstMeasurement(t *testing.T) {
	html := renderUI("platforms", platformsView{Refreshing: true, Waiting: true})
	if !strings.Contains(html, "Checking every platform") || !strings.Contains(html, "data-df-refreshing") || strings.Contains(html, "No providers") {
		t.Fatal(html)
	}
}

func TestPagesShowTheirLastCopyAtOnce(t *testing.T) {
	var made atomic.Int32
	var broken atomic.Bool
	gate := make(chan struct{}, 10)
	glance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/home":
			io.WriteString(w, "page shell")
		case "/api/pages/apps/content/":
			io.WriteString(w, "live apps")
		case "/api/pages/home/content/":
			<-gate
			if broken.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, "copy %d %s", made.Add(1), strings.Repeat("<li>news</li>", 500))
		default:
			http.NotFound(w, r)
		}
	}))
	defer glance.Close()
	u, _ := url.Parse(glance.URL)
	gateway := newGateway(u, u, nil, nil, nil)
	copies := newPageCopies(u)
	get := func(h http.Handler, path, cookie string, headers ...string) (*httptest.ResponseRecorder, string) {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Cookie", cookie)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w, w.Body.String()
	}

	// Through the gateway: nobody without a session sees a copy, even once there is one.
	gate <- struct{}{}
	if w, body := get(gateway, "/api/pages/home/content/", "session=valid"); w.Code != 200 || !strings.HasPrefix(body, "copy 1 ") || strings.Contains(body, "data-df-copy") {
		t.Fatalf("first copy: %d %.40s", w.Code, body)
	}
	if w, body := get(gateway, "/api/pages/home/content/", "session=other"); w.Code != http.StatusUnauthorized || strings.Contains(body, "copy") {
		t.Fatalf("no session: %d %.40s", w.Code, body)
	}
	if w, body := get(gateway, "/api/pages/home/content/", "session=valid"); w.Code != 200 || !strings.HasPrefix(body, "copy 1 ") {
		t.Fatalf("a young copy is reused: %.40s", body)
	}
	// Pages the bridge draws are never copied; packed when the browser takes it.
	if _, body := get(gateway, "/api/pages/apps/content/", "session=valid"); body != "live apps" {
		t.Fatal(body)
	}
	w, _ := get(gateway, "/api/pages/home/content/", "session=valid", "Accept-Encoding", "br, gzip;q=0.8")
	z, err := gzip.NewReader(w.Body)
	if err != nil || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal(err, w.Header())
	}
	if raw, _ := io.ReadAll(z); !strings.HasPrefix(string(raw), "copy 1 ") {
		t.Fatalf("packed: %.40s", raw)
	}
	if w, _ := get(gateway, "/api/pages/home/content/", "session=valid", "Accept-Encoding", "gzip;q=0"); w.Header().Get("Content-Encoding") != "" {
		t.Fatal("packed for a browser that refuses it")
	}

	// An old copy comes at once, marked, while one new copy is made.
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { copies.serve(w, r, "home") })
	age := func() {
		page := copies.page("home")
		page.settle()
		page.mu.Lock()
		page.value.made = time.Now().Add(-2 * time.Hour)
		page.mu.Unlock()
		page.expire(copyFresh)
	}
	gate <- struct{}{}
	get(serve, "/", "session=valid")
	age()
	for range 4 {
		if _, body := get(serve, "/", "session=valid"); !strings.HasPrefix(body, "copy 2 ") || !strings.Contains(body, `data-df-copy="`) {
			t.Fatalf("the last copy at once: %.60s", body)
		}
	}
	gate <- struct{}{}
	if _, body := get(serve, "/?fresh", "session=valid"); !strings.HasPrefix(body, "copy 3 ") || strings.Contains(body, "data-df-copy") || made.Load() != 3 {
		t.Fatalf("?fresh waits for the one new copy: %.60s, %d made", body, made.Load())
	}
	// When Glance fails, the last copy stays, and ?fresh says so.
	broken.Store(true)
	age()
	gate <- struct{}{}
	if w, _ := get(serve, "/?fresh", "session=valid"); w.Code != http.StatusBadGateway {
		t.Fatalf("a failed update: %d", w.Code)
	}
	if w, body := get(serve, "/", "session=valid"); w.Code != 200 || !strings.HasPrefix(body, "copy 3 ") {
		t.Fatalf("the last copy stays: %d %.60s", w.Code, body)
	}
}

func TestGatewayPacksTextOnly(t *testing.T) {
	glance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		case "/a.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
		}
		io.WriteString(w, strings.Repeat("a", 5000))
	}))
	defer glance.Close()
	u, _ := url.Parse(glance.URL)
	gateway := newGateway(u, u, nil, nil, nil)
	for path, packed := range map[string]bool{"/a.css": true, "/a.jpg": false} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if got := w.Header().Get("Content-Encoding") == "gzip"; got != packed || packed && w.Header().Get("Content-Length") != fmt.Sprint(w.Body.Len()) {
			t.Errorf("%s: %v, %d bytes", path, w.Header(), w.Body.Len())
		}
	}
}
