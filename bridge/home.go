package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Snapshots never wait for upstream I/O in a Glance request. Failed refreshes
// retain the last complete snapshot; a partial first retrieval is labelled.
type homeSnapshot[T any] struct {
	Data       []T        `json:"items"`
	State      string     `json:"state"`
	Notice     string     `json:"notice,omitempty"`
	MeasuredAt *time.Time `json:"measuredAt,omitempty"`
	Stale      bool       `json:"stale"`
}

type snapshotCache[T any] struct {
	mu         sync.Mutex
	snapshot   homeSnapshot[T]
	next       time.Time
	refreshing bool
	complete   bool
	fails      int
}

func (c *snapshotCache[T]) get(ttl time.Duration, load func() ([]T, string, string)) homeSnapshot[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.refreshing && !time.Now().Before(c.next) {
		started := time.Now()
		c.refreshing = true
		go func() {
			items, state, notice := load()
			at := time.Now()
			c.mu.Lock()
			defer c.mu.Unlock()
			c.refreshing = false
			// Slower each time it fails, up to six hours.
			c.next = at.Add(min(5*time.Minute<<min(c.fails, 7), 6*time.Hour))
			c.fails++
			if state == "ready" {
				c.complete = true
				c.fails = 0
				// Keep the refresh cadence independent of upstream latency.
				c.next = started.Add(ttl)
				c.snapshot = homeSnapshot[T]{Data: items, State: state, MeasuredAt: &at}
			} else {
				if !c.complete {
					c.snapshot.Data = items
				}
				c.snapshot.State, c.snapshot.Notice = state, notice
				c.snapshot.Stale = c.complete
			}
		}()
	}
	result := c.snapshot
	if result.Data == nil {
		result.Data = []T{}
	}
	if result.State == "" {
		result.State, result.Notice = "loading", "Loading snapshot…"
	}
	if result.MeasuredAt != nil && time.Since(*result.MeasuredAt) >= ttl {
		result.Stale = true
		if result.Notice == "" {
			result.Notice = "Stale snapshot · refreshing in the background."
		}
	}
	return result
}

type todoTask struct {
	ID          string          `json:"id"`
	Content     string          `json:"content"`
	Description string          `json:"description"`
	Priority    int             `json:"priority"`
	Due         json.RawMessage `json:"due"`
	Checked     bool            `json:"checked"`
	Deleted     bool            `json:"is_deleted"`
	CompletedAt *time.Time      `json:"completed_at"`
}

type gseQuote struct {
	Name   string  `json:"name"`
	Price  float64 `json:"price"`
	Change float64 `json:"change"`
	Volume int64   `json:"volume"`
}

var todoCache snapshotCache[todoTask]
var gseCache snapshotCache[gseQuote]
var todoClient = &http.Client{Timeout: 15 * time.Second, Transport: newGuard(nil, false)}
var gseClient = &http.Client{Timeout: 30 * time.Second, Transport: newGuard(nil, false)}

const todoURL = "https://api.todoist.com/api/v1/tasks"
const gseURL = "https://dev.kwayisi.org/apis/gse/live"

func startHomeSnapshots() {
	getTodoSnapshot()
	getGSESnapshot()
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			getTodoSnapshot()
			getGSESnapshot()
		}
	}()
}

func handleTodo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, getTodoSnapshot())
}

func getTodoSnapshot() homeSnapshot[todoTask] {
	if strings.TrimSpace(os.Getenv("TODOIST_TOKEN")) == "" {
		return homeSnapshot[todoTask]{Data: []todoTask{}, State: "unconfigured", Notice: "Set TODOIST_TOKEN to see all incomplete tasks."}
	}
	return todoCache.get(5*time.Minute, func() ([]todoTask, string, string) {
		return fetchTodo(todoURL, os.Getenv("TODOIST_TOKEN"))
	})
}

func handleGSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, getGSESnapshot())
}

func getGSESnapshot() homeSnapshot[gseQuote] {
	return gseCache.get(30*time.Minute, func() ([]gseQuote, string, string) {
		return fetchGSE(gseURL)
	})
}

// Do not include upstream bodies, tokens, or transport URLs in diagnostics.
func homeJSON(ctx context.Context, client *http.Client, raw, token string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return 0, fmt.Errorf("invalid request")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request timed out or upstream unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	if err := dec.Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid JSON response")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return resp.StatusCode, fmt.Errorf("invalid or oversized response")
	}
	return resp.StatusCode, nil
}

func fetchTodo(endpoint, token string) ([]todoTask, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	items := []todoTask{}
	seen, cursors := map[string]bool{}, map[string]bool{}
	cursor := ""
	for page := 0; page < 1000; page++ {
		u, err := url.Parse(endpoint)
		if err != nil {
			return items, "unavailable", "Todoist request could not be configured."
		}
		q := u.Query()
		q.Set("limit", "100")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		u.RawQuery = q.Encode()
		var response struct {
			Results    *[]todoTask     `json:"results"`
			NextCursor json.RawMessage `json:"next_cursor"`
		}
		code, err := homeJSON(ctx, todoClient, u.String(), token, &response)
		if code == 401 || code == 403 {
			return items, "auth-error", "Todoist authentication failed · check TODOIST_TOKEN."
		}
		failure := ""
		if err != nil {
			failure = err.Error()
		} else if response.Results == nil || len(response.NextCursor) == 0 {
			failure = "unexpected pagination response"
		}
		if failure != "" {
			state := "unavailable"
			if page > 0 {
				state = "incomplete"
			}
			return items, state, "Todoist retrieval " + state + " · " + failure + "."
		}
		for _, task := range *response.Results {
			if task.ID == "" || task.Content == "" {
				return items, "incomplete", "Todoist returned an invalid task · retrieval incomplete."
			}
			if !task.Checked && !task.Deleted && task.CompletedAt == nil && !seen[task.ID] {
				seen[task.ID] = true
				items = append(items, task)
			}
		}
		if string(response.NextCursor) == "null" {
			return items, "ready", ""
		}
		if err := json.Unmarshal(response.NextCursor, &cursor); err != nil {
			return items, "incomplete", "Todoist pagination was invalid · retrieval incomplete."
		}
		if cursor == "" {
			return items, "ready", ""
		}
		if cursors[cursor] {
			return items, "incomplete", "Todoist pagination repeated · retrieval incomplete."
		}
		cursors[cursor] = true
	}
	return items, "incomplete", "Todoist pagination limit reached · retrieval incomplete."
}

func fetchGSE(endpoint string) ([]gseQuote, string, string) {
	var quotes []gseQuote
	_, err := homeJSON(context.Background(), gseClient, endpoint, "", &quotes)
	if err != nil {
		return nil, "unavailable", "GSE unavailable · Kwayisi " + err.Error() + "."
	}
	if len(quotes) == 0 {
		return nil, "unavailable", "GSE unavailable · Kwayisi returned no quotes."
	}
	for _, quote := range quotes {
		if quote.Name == "" || quote.Price <= 0 || quote.Volume < 0 {
			return nil, "unavailable", "GSE unavailable · Kwayisi returned invalid quotes."
		}
	}
	return quotes, "ready", ""
}
