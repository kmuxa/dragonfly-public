package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGatewayRoutes(t *testing.T) {
	upstream := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Cookie") != "session=test" || r.Header.Get("X-Forwarded-Proto") != "https" {
				t.Error("proxy lost session or forwarded protocol")
			}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Set-Cookie", "upstream=test; HttpOnly")
			io.WriteString(w, name+" "+r.Method+" "+r.URL.RequestURI())
		}))
	}
	glance, gatus := upstream("glance"), upstream("gatus")
	defer glance.Close()
	defer gatus.Close()
	glanceURL, _ := url.Parse(glance.URL)
	gatusURL, _ := url.Parse(gatus.URL)
	gateway := newGateway(glanceURL, gatusURL, nil)
	for _, tc := range []struct{ path, want string }{
		{"/home", "glance GET /home"},
		{"/services", "glance GET /services"},
		{"/muxaase", "glance GET /muxaase"},
		{"/assets/dragonfly.css", "glance GET /assets/dragonfly.css"},
		{"/deployments", "glance GET /deployments"}, // Never route browsers to private bridge APIs.
		{"/gatus-other", "glance GET /gatus-other"},
		{"/gatus/", "gatus GET /"},
		{"/gatus/endpoints/live_api", "gatus GET /endpoints/live_api"},
		{"/gatus/api/v1/endpoints/statuses?page=2", "gatus GET /api/v1/endpoints/statuses?page=2"},
		{"/gatus/api/v1/endpoints/live_api/health/badge.svg", "gatus GET /api/v1/endpoints/live_api/health/badge.svg"},
		{"/gatus/js/app.js", "gatus GET /js/app.js"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.path, nil)
			r.Header.Set("Cookie", "session=test")
			r.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			gateway.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != tc.want || w.Header().Get("Set-Cookie") == "" {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestGatewayRedirectsAndUnavailableUpstreams(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/?from=index", http.StatusMovedPermanently)
	}))
	u, _ := url.Parse(upstream.URL)
	gateway := newGateway(u, u, nil)
	for _, tc := range []struct {
		path, location string
		status         int
	}{
		{"/gatus?view=all", "/gatus/?view=all", 308},
		{"/gatus/index.html", "/gatus/?from=index", 301},
		{"/home", "/?from=index", 301},
	} {
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Fatalf("redirect: %d %q", w.Code, w.Header().Get("Location"))
		}
	}
	upstream.Close()
	for _, path := range []string{"/", "/gatus/"} {
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), upstream.URL) {
			t.Fatalf("upstream failure: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestHomeRefreshRequiresGlanceSession(t *testing.T) {
	t.Setenv("TODOIST_TOKEN", "")
	// Preload GSE so this authorization test never contacts an external host.
	old := gseCache.snapshot
	oldNext := gseCache.next
	gseCache.snapshot = homeSnapshot[gseQuote]{Data: []gseQuote{{Name: "GCB", Price: 10}}, State: "ready"}
	gseCache.next = time.Now().Add(time.Hour)
	t.Cleanup(func() { gseCache.snapshot, gseCache.next = old, oldNext })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/home" {
			t.Error("authorization must not update Home widgets")
		}
		if r.Header.Get("Cookie") != "session=valid" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.Write([]byte("authenticated page shell"))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	gateway := newGateway(u, u, nil)
	for _, authorized := range []bool{false, true} {
		r := httptest.NewRequest("GET", "/api/home/snapshots", nil)
		if authorized {
			r.Header.Set("Cookie", "session=valid")
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		want := http.StatusUnauthorized
		if authorized {
			want = http.StatusOK
		}
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || (!authorized && strings.Contains(w.Body.String(), "GCB")) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
