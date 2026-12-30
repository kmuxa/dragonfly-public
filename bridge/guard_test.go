package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGuardLeavesRefusalsAlone(t *testing.T) {
	var hits atomic.Int32
	code, after := http.StatusForbidden, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if after != "" {
			w.Header().Set("Retry-After", after)
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	told := make(chan string, 10)
	old := guardNotify
	guardNotify = func(text string) { told <- text }
	defer func() { guardNotify = old }()
	try := func(c *http.Client, path, token string) error {
		r, _ := http.NewRequest("GET", srv.URL+path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.Do(r)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	// Without a sign-in: an hour, then two; other addresses go on.
	g := newGuard(nil, false)
	c := &http.Client{Transport: g}
	for range 50 {
		try(c, "/a", "")
	}
	if hits.Load() != 1 {
		t.Fatalf("contacted %d times", hits.Load())
	}
	try(c, "/b", "")
	if hits.Load() != 2 {
		t.Fatal("another address was blocked too")
	}
	key := strings.TrimPrefix(srv.URL, "http://") + "/a"
	g.blocks[key].until = time.Now().Add(-time.Second)
	try(c, "/a", "")
	if wait := time.Until(g.blocks[key].until); wait < 119*time.Minute || wait > 121*time.Minute {
		t.Fatalf("second wait %v", wait)
	}

	// A limit covers the host, for as long as it asks.
	hits.Store(0)
	code, after = http.StatusTooManyRequests, "36000"
	g = newGuard(nil, false)
	c = &http.Client{Transport: g}
	try(c, "/a", "")
	if err := try(c, "/b", ""); err == nil || hits.Load() != 1 {
		t.Fatalf("limit ignored: %v, %d", err, hits.Load())
	}
	if wait := time.Until(g.blocks[strings.TrimPrefix(srv.URL, "http://")].until); wait < 9*time.Hour {
		t.Fatalf("Retry-After ignored: %v", wait)
	}

	// Your own sign-in: never again until a restart, and you're told once.
	for _, private := range []bool{false, true} {
		hits.Store(0)
		code, after = http.StatusUnauthorized, ""
		c = &http.Client{Transport: newGuard(nil, private)}
		for range 20 {
			token := "secret"
			if private {
				token = ""
			}
			try(c, "/tasks", token)
		}
		if hits.Load() != 1 {
			t.Fatalf("private=%v: contacted %d times", private, hits.Load())
		}
		select {
		case m := <-told:
			if !strings.Contains(m, "Next:") || strings.Contains(m, "secret") {
				t.Fatalf("message %q", m)
			}
		case <-time.After(time.Second):
			t.Fatal("not told")
		}
	}
	if len(told) != 0 {
		t.Fatal("told more than once")
	}
}

func TestSnapshotFailuresSlowDown(t *testing.T) {
	var c snapshotCache[int]
	for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
		c.next = time.Time{}
		c.get(time.Minute, func() ([]int, string, string) { return nil, "unavailable", "" })
		for range 200 {
			c.mu.Lock()
			done := !c.refreshing
			c.mu.Unlock()
			if done {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if wait := time.Until(c.next); wait < want-time.Minute || wait > want {
			t.Fatalf("failure %d waits %v, want %v", i+1, wait, want)
		}
	}
}
