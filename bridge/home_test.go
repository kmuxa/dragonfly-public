package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTodoPagination(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Query().Get("limit") != "100" || r.URL.Query().Get("query") != "" {
			t.Error("must request all tasks with server-side authentication")
		}
		if calls == 1 {
			w.Write([]byte(`{"results":[{"id":"a","content":"Later task","priority":4,"due":{"date":"2026-12-01","string":"Dec 1"}}],"next_cursor":"next + page"}`))
		} else {
			if r.URL.Query().Get("cursor") != "next + page" {
				t.Error("cursor not preserved")
			}
			w.Write([]byte(`{"results":[{"id":"a","content":"Duplicate"},{"id":"b","content":"No due date"},{"id":"c","content":"Completed","checked":true},{"id":"d","content":"Deleted","is_deleted":true}],"next_cursor":null}`))
		}
	}))
	defer srv.Close()
	items, state, notice := fetchTodo(srv.URL, "fixture")
	if calls != 2 || state != "ready" || notice != "" || len(items) != 2 || items[0].Priority != 4 || !strings.Contains(string(items[0].Due), "2026-12-01") || items[1].ID != "b" {
		t.Fatalf("pagination/date/priority: %+v %s %s", items, state, notice)
	}
}

func TestTodoErrorsAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name, body, state string
		code              int
	}{
		{"empty", `{"results":[],"next_cursor":null}`, "ready", 200},
		{"missing-results", `{"next_cursor":null}`, "unavailable", 200},
		{"missing-cursor", `{"results":[]}`, "unavailable", 200},
		{"null-results", `{"results":null,"next_cursor":null}`, "unavailable", 200},
		{"auth", `secret-token`, "auth-error", 401},
		{"forbidden", `secret-token`, "auth-error", 403},
		{"rate-limit", `secret-token`, "unavailable", 429},
		{"malformed", `{`, "unavailable", 200},
		{"trailing", `{"results":[],"next_cursor":null} trailing`, "unavailable", 200},
		{"repeated", `{"results":[{"id":"a","content":"A"}],"next_cursor":"same"}`, "incomplete", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code); w.Write([]byte(tc.body)) }))
			defer srv.Close()
			_, state, notice := fetchTodo(srv.URL, "secret-token")
			if state != tc.state || strings.Contains(notice, "secret-token") {
				t.Fatalf("state/diagnostic: %s %s", state, notice)
			}
		})
	}
	t.Setenv("TODOIST_TOKEN", "")
	w := httptest.NewRecorder()
	handleTodo(w, httptest.NewRequest("GET", "/todo", nil))
	var result homeSnapshot[todoTask]
	json.Unmarshal(w.Body.Bytes(), &result)
	if result.State != "unconfigured" || len(result.Data) != 0 || result.Notice == "" {
		t.Fatal(w.Body.String())
	}
}

func TestTodoIncompleteRetrieval(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Write([]byte(`{"results":[{"id":"a","content":"A"}],"next_cursor":"next"}`))
		} else {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	items, state, _ := fetchTodo(srv.URL, "fixture")
	if state != "incomplete" || len(items) != 1 {
		t.Fatal("partial retrieval must not look empty or complete")
	}
}

func waitSnapshot[T any](t *testing.T, cache *snapshotCache[T]) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cache.mu.Lock()
		running := cache.refreshing
		cache.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("snapshot did not finish")
}

func TestHomeSnapshotAsyncCacheAndStale(t *testing.T) {
	var cache snapshotCache[gseQuote]
	var calls atomic.Int32
	gate := make(chan struct{})
	load := func() ([]gseQuote, string, string) {
		calls.Add(1)
		<-gate
		return []gseQuote{{Name: "GCB", Price: 10}}, "ready", ""
	}
	start := time.Now()
	first := cache.get(30*time.Minute, load)
	if time.Since(start) > 100*time.Millisecond || first.State != "loading" || first.Data == nil {
		t.Fatal("Glance request blocked or loading state missing")
	}
	cache.get(30*time.Minute, load)
	close(gate)
	waitSnapshot(t, &cache)
	result := cache.get(30*time.Minute, load)
	if calls.Load() != 1 || result.State != "ready" || result.Stale || result.MeasuredAt == nil || len(result.Data) != 1 {
		t.Fatalf("cache/coalescing: %+v", result)
	}
	stamp := *result.MeasuredAt
	cache.mu.Lock()
	cache.next = time.Now().Add(-time.Second)
	cache.mu.Unlock()
	fail := func() ([]gseQuote, string, string) { return nil, "unavailable", "Kwayisi timed out" }
	cache.get(30*time.Minute, fail)
	waitSnapshot(t, &cache)
	result = cache.get(30*time.Minute, fail)
	if !result.Stale || result.State != "unavailable" || len(result.Data) != 1 || !result.MeasuredAt.Equal(stamp) || result.Notice == "" {
		t.Fatalf("last successful quote/time lost: %+v", result)
	}
}

func TestGSETimeoutAndInvalidSnapshots(t *testing.T) {
	if gseClient.Timeout != 30*time.Second || todoClient.Timeout != 15*time.Second {
		t.Fatal("dedicated timeouts changed")
	}
	old := gseClient
	gseClient = &http.Client{Timeout: 20 * time.Millisecond}
	t.Cleanup(func() { gseClient = old })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	_, state, notice := fetchGSE(slow.URL)
	if state != "unavailable" || !strings.Contains(notice, "timed out") {
		t.Fatal(state, notice)
	}
	for _, body := range []string{`[]`, `null`, `{}`, `[{}]`, `[{"name":"GCB","price":-1}]`, `[{"name":"GCB","price":10}] trailing`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
		_, state, _ := fetchGSE(srv.URL)
		srv.Close()
		if state != "unavailable" {
			t.Fatalf("accepted %s", body)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`[{"name":"GCB","price":10,"change":1,"volume":100}]`))
	}))
	defer srv.Close()
	quotes, state, _ := fetchGSE(srv.URL)
	if state != "ready" || len(quotes) != 1 || quotes[0].Change != 1 {
		t.Fatal(quotes, state)
	}
}
