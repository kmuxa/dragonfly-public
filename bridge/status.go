package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Existing /status keys remain available; latencyAvailable distinguishes zero from absent.
type serviceStatus struct {
	Name              string     `json:"name"`
	Label             string     `json:"label"`
	IconURL           string     `json:"iconUrl"`
	SignIn            string     `json:"signin"`
	Status            string     `json:"status"`
	State             string     `json:"state"`
	Description       string     `json:"description"`
	LatencyMs         int64      `json:"latencyMs"`
	LatencyAvailable  bool       `json:"latencyAvailable"`
	Category          string     `json:"category"`
	MeasurementSource string     `json:"measurementSource"`
	MeasurementURL    string     `json:"measurementUrl,omitempty"`
	MeasuredAt        *time.Time `json:"measuredAt,omitempty"`
	Fresh             bool       `json:"fresh"`
	StatusLabel       string     `json:"statusLabel"`
	Reason            string     `json:"reason,omitempty"` // why a check of yours failed, in a few words
}

const (
	statusCacheTTL = 5 * time.Minute
	// How long a page waits for something never measured before: it then says it
	// is checking, and asks again by itself (monitoring.js).
	pageWait = time.Second
	// How long a Gatus check of one provider waits for a fresh measurement.
	checkWait = 30 * time.Second
)

var statusBoard lastGood[[]serviceStatus]

// The internal Gatus route and dashboard share one snapshot, including providers
// omitted by STATUS_BOARD. News-only entries are never probed.
func providerNames() []string {
	names := []string{}
	for _, p := range monitoring.Providers {
		if !p.NewsOnly {
			names = append(names, p.ID)
		}
	}
	if selected, set := os.LookupEnv("STATUS_BOARD"); set {
		names = append(names, splitList(selected)...)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, name := range names {
		hidden := false
		for _, p := range monitoring.Providers {
			if p.ID == name && p.NewsOnly {
				hidden = true
			}
		}
		if !hidden && !seen[name] {
			out = append(out, name)
			seen[name] = true
		}
	}
	return out
}

// statusSnapshot is every provider as last measured. An older one than
// statusCacheTTL is measured again behind the answer, or waited for up to after.
func statusSnapshot(after time.Duration) ([]serviceStatus, time.Time, bool) {
	last, at, refreshing := statusBoard.get(statusCacheTTL, max(pageWait, after), after, func() []serviceStatus { return probeAll(providerNames()) })
	out := append([]serviceStatus{}, last...)
	for i := range out {
		out[i].Fresh = measurementFresh(out[i].MeasuredAt, statusCacheTTL)
	}
	return out, at, refreshing
}
func measurementFresh(at *time.Time, ttl time.Duration) bool {
	return at != nil && !at.IsZero() && time.Since(*at) < ttl && time.Until(*at) < time.Minute
}

// sortProviders orders Platforms: categories A to Z, and providers A to Z
// within each, ignoring case.
func sortProviders(list []serviceStatus) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := strings.ToLower(list[i].Category), strings.ToLower(list[j].Category)
		if a != b {
			return a < b
		}
		return strings.ToLower(list[i].Label) < strings.ToLower(list[j].Label)
	})
}
func handleStatus(w http.ResponseWriter, _ *http.Request) {
	selected, at, _ := selectedStatus()
	writeJSON(w, http.StatusOK, map[string]any{"services": selected, "cachedAt": at, "cacheSeconds": 300})
}

// selectedStatus is what Platforms shows, in its order, when it was measured,
// and whether a newer measurement is on its way.
func selectedStatus() ([]serviceStatus, time.Time, bool) {
	all, at, refreshing := statusSnapshot(0)
	selected := all
	if raw, set := os.LookupEnv("STATUS_BOARD"); set {
		selected = []serviceStatus{}
		for _, name := range splitList(raw) {
			for _, s := range all {
				if s.Name == name {
					selected = append(selected, s)
					break
				}
			}
		}
	}
	sortProviders(selected)
	return selected, at, refreshing
}
func handleProviderStatus(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "Loopback only", http.StatusForbidden)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/status/providers/")
	known := false
	for _, p := range monitoring.Providers {
		if p.ID == id && !p.NewsOnly {
			known = true
			break
		}
	}
	if !known {
		http.NotFound(w, r)
		return
	}
	all, _, _ := statusSnapshot(checkWait)
	for _, s := range all {
		if s.Name == id {
			writeJSON(w, http.StatusOK, s)
			return
		}
	}
	http.NotFound(w, r)
}
func probeAll(names []string) []serviceStatus {
	visible := []string{}
	for _, name := range names {
		hidden := false
		for _, p := range monitoring.Providers {
			if strings.EqualFold(p.ID, name) && p.NewsOnly {
				hidden = true
				break
			}
		}
		if !hidden {
			visible = append(visible, name)
		}
	}
	out := make([]serviceStatus, len(visible))
	sources := newProviderSources()
	jobs := make(chan int)
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				out[i] = probeWithSources(visible[i], sources)
			}
		}()
	}
	for i := range visible {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}
func probe(name string) serviceStatus { return probeWithSources(name, newProviderSources()) }
func probeWithSources(name string, sources *providerSources) serviceStatus {
	key := "SVC_" + strings.ToUpper(name) + "_"
	p := providerConfig{Label: titleCase(name), Icon: "mdi:cloud-outline", Category: "Other"}
	for _, provider := range monitoring.Providers {
		if provider.ID == name {
			p = provider
			break
		}
	}
	s := serviceStatus{Name: name, Label: envOr(key+"LABEL", p.Label), IconURL: iconURL(envOr(key+"ICON", p.Icon)), SignIn: safeURL(os.Getenv(key + "URL")), Status: safeURL(os.Getenv(key + "STATUS_URL")), State: "unknown", Category: p.Category, MeasurementSource: "unconfigured", StatusLabel: "Status"}
	api := safeURL(os.Getenv(key + "STATUS_API"))
	if p.Adapter != "" {
		probeAdapter(&s, p, api, sources)
		return s
	}
	if api != "" {
		probeProviderJSON(&s, api, sources)
	} else if s.Status != "" && p.StatusFormat == "reachability" {
		probeReachable(&s, s.Status)
	} else if s.Status != "" {
		base := strings.TrimRight(s.Status, "/")
		if !probeProviderJSON(&s, base+"/api/v2/status.json", sources) && p.StatusFormat != "statuspage" {
			if !probeProviderJSON(&s, base+"/summary.json", sources) {
				probeReachable(&s, s.Status)
			}
		}
	} else if s.SignIn != "" {
		probeReachable(&s, s.SignIn)
	} else {
		s.Description = "no URL configured"
	}
	return s
}
func probeProviderJSON(s *serviceStatus, raw string, sources *providerSources) bool {
	response := sources.get(raw)
	s.MeasurementSource = "provider-api"
	s.MeasurementURL = response.url
	s.MeasuredAt = &response.at
	s.Fresh = measurementFresh(s.MeasuredAt, statusCacheTTL)
	var doc map[string]any
	err := response.err
	if err == nil {
		err = json.Unmarshal(response.body, &doc)
	}
	if err == nil {
		state, description, source := parseProviderStatus(doc)
		if source != "" {
			s.State, s.Description, s.MeasurementSource = state, description, source
			s.Fresh = true
			s.LatencyAvailable = true
			s.LatencyMs = response.latency
			return true
		}
		err = fmt.Errorf("unsupported status fields")
	}
	s.Description = "Provider status unavailable: " + providerFailure(err)
	return false
}
func parseProviderStatus(doc map[string]any) (string, string, string) {
	if st, ok := doc["status"].(map[string]any); ok {
		state := ""
		switch st["indicator"] {
		case "none":
			state = "ok"
		case "minor", "maintenance":
			state = "minor"
		case "major", "critical":
			state = "major"
		}
		if state != "" {
			desc, _ := st["description"].(string)
			return state, desc, "statuspage"
		}
	}
	// Explicit, known values only. Arbitrary status strings must never mean healthy.
	if st, ok := doc["status"].(string); ok {
		switch st {
		case "ok":
			return "ok", "All Systems Operational", "status-json"
		case "active":
			return "minor", "Active", "status-json"
		}
	}
	if page, ok := doc["page"].(map[string]any); ok {
		if st, ok := page["status"].(string); ok {
			switch strings.ToUpper(st) {
			case "UP", "OPERATIONAL":
				return "ok", titleCase(st), "instatus"
			case "DEGRADED", "DEGRADE":
				return "minor", titleCase(st), "instatus"
			case "DOWN", "PARTIALOUTAGE", "MAJOROUTAGE", "OUTAGE":
				return "major", titleCase(st), "instatus"
			case "UNDERMAINTENANCE":
				return "minor", titleCase(st), "instatus"
			}
		}
	}
	return "unknown", "Unsupported provider status format", ""
}
func probeReachable(s *serviceStatus, url string) {
	s.MeasurementSource = "http-reachability"
	s.MeasurementURL = publicSourceURL(url)
	start := time.Now()
	resp, err := providerClient.Get(url)
	measured := time.Now()
	s.MeasuredAt = &measured
	s.Fresh = true
	if err != nil {
		s.State, s.Description = "down", "HTTP reachability: unreachable"
		if url == s.Status {
			s.State = "unknown"
			s.Description += "; service health unknown"
		}
		return
	}
	resp.Body.Close()
	s.LatencyMs = time.Since(start).Milliseconds()
	s.LatencyAvailable = true
	switch {
	case resp.StatusCode >= 500 && url != s.Status:
		s.State, s.Description = "major", "HTTP reachability: HTTP "+resp.Status
	case resp.StatusCode >= 400:
		s.State, s.Description = "unknown", "HTTP reachability: HTTP "+resp.Status+"; service health unknown"
	case url == s.Status:
		s.State, s.Description = "unknown", "Status website reachable; service health unknown"
	default:
		s.State, s.Description = "ok", "HTTP reachability only; service health unverified"
	}
}
func iconURL(spec string) string {
	prefix, name, ok := strings.Cut(spec, ":")
	if !ok {
		return spec
	}
	switch prefix {
	case "si":
		return "https://cdn.jsdelivr.net/npm/simple-icons@latest/icons/" + name + ".svg"
	case "di":
		return "https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons/svg/" + name + ".svg"
	case "sh":
		if base, ok := strings.CutSuffix(name, ".png"); ok { // some have no SVG
			return "https://cdn.jsdelivr.net/gh/selfhst/icons@main/png/" + base + ".png"
		}
		return "https://cdn.jsdelivr.net/gh/selfhst/icons@main/svg/" + name + ".svg"
	case "mdi":
		return "https://cdn.jsdelivr.net/npm/@mdi/svg@latest/svg/" + name + ".svg"
	}
	return spec
}
func titleCase(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "_", " "))
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
