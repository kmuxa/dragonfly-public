// bridge is a tiny helper behind Glance. It turns iCal (.ics) feeds into JSON
// (each ICS_<NAME> env var, comma-separated URLs, is served at /events/<name>)
// and aggregates provider status, deployment health, and optional news feeds.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // resolve TZIDs even on minimal images

	"github.com/apognu/gocal"
)

const cacheTTL = 10 * time.Minute

type event struct {
	Title    string    `json:"title"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	AllDay   bool      `json:"allDay"`
	Location string    `json:"location,omitempty"`
	URL      string    `json:"url,omitempty"`
}

type cached struct {
	at     time.Time
	events []event
}

var (
	now    = time.Now // swapped in tests
	client = &http.Client{Timeout: 15 * time.Second}
	mu     sync.Mutex
	cache  = map[string]cached{}
)

func main() {
	providersOnly := flag.Bool("providers-only", false, "serve only provider status APIs on loopback")
	gatusOutput := flag.String("gatus-config", "", "write deployment checks for Gatus and exit")
	flag.Parse()
	var err error
	monitoring, err = readMonitoring(envOr("MONITORING_CONFIG", "config/monitoring.json"))
	if err != nil {
		log.Fatalf("monitoring configuration: %v", err)
	}
	inventory := os.Getenv("HOMELAB_INVENTORY")
	// Container control is off unless DOCKER_PROXY_URL names a socket proxy.
	if raw := os.Getenv("DOCKER_PROXY_URL"); raw != "" && !*providersOnly {
		if control, err = newContainerControl(raw); err != nil {
			log.Fatalf("container control: %v", err)
		}
		if control.origin == "" {
			log.Printf("container control: PUBLIC_URL is not an http(s) address; every action will be refused")
		}
	}
	if *gatusOutput != "" {
		if err := writeGatusDeployments(*gatusOutput); err != nil {
			log.Fatal(err)
		}
		// Gatus starts with the current home lab checks; the server keeps them current.
		w := homelabWatcher{output: filepath.Join(filepath.Dir(*gatusOutput), homelabFile)}
		if inventory != "" {
			w.inventory = inventory
			w.sync()
		} else {
			w.write(nil)
		}
		return
	}
	addr := envOr("BRIDGE_ADDR", "127.0.0.1:7801")
	if !*providersOnly {
		go serveGateway()
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	if !*providersOnly {
		http.HandleFunc("/events/", handleEvents)
		http.HandleFunc("/deployments", handleDeployments)
		http.HandleFunc("/news", handleNews)
		http.HandleFunc("/social", handleSocial)
		http.HandleFunc("/todo", handleTodo)
		http.HandleFunc("/markets/gse", handleGSE)
		http.HandleFunc("GET /containers", handleContainers)
		if control != nil {
			log.Printf("container control: on, through the Docker socket proxy")
			go control.watch(time.Minute)
		}
		// Warm and refresh Home snapshots without delaying listener startup.
		startHomeSnapshots()
		if inventory != "" {
			// Without a Gatus config directory, only the page's Others rows are kept.
			w := &homelabWatcher{inventory: inventory}
			if dir := os.Getenv("GATUS_CONFIG_PATH"); dir != "" {
				if info, err := os.Stat(dir); err == nil && info.IsDir() {
					w.output = filepath.Join(dir, homelabFile)
				}
			}
			go w.run(nil)
		}
	}
	http.HandleFunc("/status", handleStatus)
	http.HandleFunc("/status/providers/", handleProviderStatus)
	log.Printf("bridge listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func handleEvents(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/events/")
	days := intParam(r, "days", 30)
	limit := intParam(r, "limit", 10)
	key := "ICS_" + strings.ToUpper(name)

	urls := splitList(os.Getenv(key))
	if len(urls) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"events": []event{}, "notice": "Set " + key + " to show events here."})
		return
	}

	all, err := load(name, urls)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	from := now()
	until := from.AddDate(0, 0, days)
	out := []event{}
	for _, e := range all {
		if e.End.After(from) && e.Start.Before(until) {
			out = append(out, e)
		}
		if len(out) == limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// load returns the merged, sorted events of a feed, refetching at most every cacheTTL.
func load(name string, urls []string) ([]event, error) {
	mu.Lock()
	c, ok := cache[name]
	mu.Unlock()
	if ok && time.Since(c.at) < cacheTTL {
		return c.events, nil
	}

	start, end := now().AddDate(0, 0, -1), now().AddDate(0, 6, 0)
	var events []event
	for _, u := range urls {
		evs, err := fetch(u, start, end)
		if err != nil {
			return nil, err
		}
		events = append(events, evs...)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Start.Before(events[j].Start) })

	mu.Lock()
	cache[name] = cached{at: time.Now(), events: events}
	mu.Unlock()
	return events, nil
}

func fetch(url string, start, end time.Time) ([]event, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetching calendar: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching calendar: HTTP %d", resp.StatusCode)
	}

	p := gocal.NewParser(resp.Body)
	p.Start, p.End = &start, &end
	p.Strict.Mode = gocal.StrictModeFailEvent
	if err := p.Parse(); err != nil {
		return nil, fmt.Errorf("parsing calendar: %w", err)
	}

	out := make([]event, 0, len(p.Events))
	for _, e := range p.Events {
		if e.Start == nil || e.Status == "CANCELLED" {
			continue
		}
		ev := event{
			Title:    e.Summary,
			Start:    *e.Start,
			AllDay:   e.RawStart.Params["VALUE"] == "DATE" || len(e.RawStart.Value) == 8,
			Location: e.Location,
			URL:      e.URL,
		}
		switch {
		case e.End != nil:
			ev.End = *e.End
		case e.Duration != nil:
			ev.End = ev.Start.Add(*e.Duration)
		default:
			ev.End = ev.Start
		}
		ev.Start, ev.End = toLocal(ev.Start, ev.AllDay), toLocal(ev.End, ev.AllDay)
		if ev.AllDay && !ev.End.After(ev.Start) {
			ev.End = ev.Start.AddDate(0, 0, 1) // keep it visible for the whole day
		}
		out = append(out, ev)
	}
	return out, nil
}

// toLocal moves t into the server's TZ. All-day dates keep their calendar day
// rather than shifting across midnight.
func toLocal(t time.Time, allDay bool) time.Time {
	if allDay {
		y, m, d := t.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	}
	return t.In(time.Local)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func intParam(r *http.Request, key string, def int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get(key)); err == nil && n > 0 {
		return n
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
