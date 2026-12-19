package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const deploymentCacheTTL = time.Minute
const gatusFreshness = 5 * time.Minute

type deploymentStatus struct {
	serviceStatus
	Kind         string          `json:"kind"`
	Featured     bool            `json:"featured,omitempty"`
	GatusURL     string          `json:"gatusUrl,omitempty"`
	Environment  string          `json:"environment"`
	Group        string          `json:"group,omitempty"`
	IconFallback string          `json:"iconFallback,omitempty"` // shown if iconUrl fails to load
	Dependencies []serviceStatus `json:"dependencies"`
	// Dev rows only: what it runs as, so /dev can add its controls.
	container, serviceID, unit string
	Control                    *rowControl `json:"control,omitempty"`
}
type deploymentEnvironment struct {
	ID       string             `json:"id"`
	Label    string             `json:"label"`
	Services []deploymentStatus `json:"services"`
	Groups   []deploymentGroup  `json:"groups,omitempty"` // Dev: section headings, in order
}
type deploymentGroup struct {
	Label string `json:"label"`
}
type gatusResult struct {
	Success   bool      `json:"success"`
	Duration  *int64    `json:"duration"` // Gatus serializes time.Duration in nanoseconds.
	Timestamp time.Time `json:"timestamp"`
}
type gatusStatus struct {
	Key     string        `json:"key"`
	Name    string        `json:"name"`
	Group   string        `json:"group"`
	Results []gatusResult `json:"results"`
}

var deploymentMu sync.Mutex
var deploymentAt time.Time
var deploymentCache []deploymentEnvironment

func handleDeployments(w http.ResponseWriter, _ *http.Request) {
	deploymentMu.Lock()
	defer deploymentMu.Unlock()
	if deploymentAt.IsZero() || time.Since(deploymentAt) >= deploymentCacheTTL {
		deploymentCache = loadDeployments()
		deploymentAt = time.Now()
	}
	writeJSON(w, http.StatusOK, map[string]any{"environments": deploymentCache, "cachedAt": deploymentAt, "cacheSeconds": 60})
}
func loadDeployments() []deploymentEnvironment {
	var gatus []gatusStatus
	// Failure leaves every unmeasured parent explicitly unknown.
	_ = fetchJSON(envOr("GATUS_API_URL", "http://127.0.0.1:8082/api/v1/endpoints/statuses"), "", &gatus)
	out := make([]deploymentEnvironment, len(monitoring.Environments))
	var wg sync.WaitGroup
	for i, e := range monitoring.Environments {
		out[i] = deploymentEnvironment{ID: e.ID, Label: e.Label, Services: make([]deploymentStatus, len(e.Deployments))}
		for j, d := range e.Deployments {
			wg.Add(1)
			go func(i, j int, e environmentConfig, d deploymentConfig) {
				defer wg.Done()
				out[i].Services[j] = loadDeployment(e.ID, d, gatus)
			}(i, j, e, d)
		}
	}
	wg.Wait()
	return append(out, loadOthers(gatus, currentServer()))
}
func loadDeployment(environment string, d deploymentConfig, gatus []gatusStatus) deploymentStatus {
	s := deploymentStatus{Kind: d.kind(), Featured: d.Featured, Environment: environment, Dependencies: []serviceStatus{}, serviceStatus: serviceStatus{Name: d.ID, Label: d.Label, IconURL: iconURL(d.Icon), SignIn: d.openURL(), Status: safeURL(os.Getenv(d.StatusEnv)), StatusLabel: "Status", State: "unknown", MeasurementSource: "unconfigured", Description: "Unconfigured: set " + d.URLEnv + " or " + d.HealthEnv}}
	if d.checkURL() != "" {
		s.MeasurementSource = "gatus"
		if s.Kind == "website" {
			s.GatusURL = gatusEndpointURL(gatusEndpointKey(d.GatusGroup, d.GatusName))
			s.Status = s.GatusURL
		}
		s.Description = "Awaiting first check"
		for _, endpoint := range gatus {
			if endpoint.Name != d.GatusName || endpoint.Group != d.GatusGroup {
				continue
			}
			if s.Kind == "website" && endpoint.Key != "" {
				s.GatusURL = gatusEndpointURL(endpoint.Key)
				s.Status = s.GatusURL
			}
			applyGatusResult(&s.serviceStatus, endpoint, "HTTP")
		}
	}
	health := d.healthURL()
	var doc map[string]any
	healthOK := false
	if health != "" {
		if s.Status == "" {
			s.Status = health
			s.StatusLabel = "Backend health"
		}
		start := time.Now()
		err := fetchJSON(health, os.Getenv(d.TokenEnv), &doc)
		if err == nil && doc != nil {
			healthOK = true
			source := "backend-health"
			if s.MeasuredAt != nil && s.Fresh {
				source = "gatus+backend-health"
			}
			t := time.Now()
			s.MeasuredAt = &t
			s.Fresh = true
			s.LatencyMs = time.Since(start).Milliseconds()
			s.LatencyAvailable = true
			description := "Backend health responded"
			if source == "gatus+backend-health" {
				if s.State == "down" {
					description = "Scheduled check failed; backend health responded"
				} else {
					description = "Scheduled check passed; backend health responded"
				}
			}
			if s.State == "unknown" {
				s.State = "ok"
			}
			s.MeasurementSource = source
			s.Description = description
			if raw, ok := jsonPath(doc, "status"); ok {
				state := healthState(raw, nil)
				if state == "major" || state == "minor" || state == "down" {
					s.State = state
				}
			}
		} else {
			s.Description = "Backend health unavailable; dependency states unknown"
			if s.MeasuredAt == nil {
				s.MeasurementSource = "backend-health"
			}
		}
	}
	for _, child := range d.Dependencies {
		c := serviceStatus{Name: child.ID, Label: child.Label, IconURL: iconURL(child.Icon), SignIn: safeURL(os.Getenv(child.URLEnv)), Status: safeURL(os.Getenv(child.StatusEnv)), StatusLabel: "Status", State: "unknown", MeasurementSource: "backend-health", Description: "Backend health unavailable"}
		if health == "" {
			c.MeasurementSource = "unconfigured"
			c.Description = "Backend health unconfigured"
		}
		if healthOK {
			c.MeasuredAt = s.MeasuredAt
			c.Fresh = true
			if value, ok := jsonPath(doc, child.StatusPath); ok {
				c.State = healthState(value, child.States)
				c.Description = "Reported by backend health"
				if c.State == "unknown" {
					c.Description = "Unrecognized backend health value"
				}
			} else {
				c.Description = "Backend health field missing: " + child.StatusPath
			}
			if child.LatencyPath != "" {
				if raw, ok := jsonPath(doc, child.LatencyPath); ok {
					if value, ok := raw.(float64); ok && value >= 0 && value < 1e12 {
						c.LatencyMs = int64(value)
						c.LatencyAvailable = true
					}
				}
			}
			if c.State == "major" || c.State == "down" || c.State == "minor" {
				if s.State == "ok" {
					s.State = "minor"
					s.Description = "Backend reports a degraded dependency"
				}
			}
		}
		// Reusing the parent health link makes the source inspectable without inventing a child status page.
		if c.Status == "" && health != "" {
			c.Status = health
			c.StatusLabel = "Backend health"
		}
		s.Dependencies = append(s.Dependencies, c)
	}
	return s
}

// applyGatusResult records the endpoint's newest result when it is fresh.
func applyGatusResult(s *serviceStatus, endpoint gatusStatus, check string) {
	var latest *gatusResult
	for i := range endpoint.Results {
		r := &endpoint.Results[i]
		if latest == nil || r.Timestamp.After(latest.Timestamp) {
			latest = r
		}
	}
	if latest == nil || latest.Timestamp.IsZero() {
		return
	}
	t := latest.Timestamp
	s.MeasuredAt = &t
	s.Fresh = time.Since(t) <= gatusFreshness && time.Until(t) < time.Minute
	if !s.Fresh {
		s.Description = "Stale: scheduled Gatus measurement"
		return
	}
	if latest.Success {
		s.State = "ok"
		s.Description = "Scheduled " + check + " check passed"
	} else {
		s.State = "down"
		s.Description = "Scheduled " + check + " check failed"
	}
	if latest.Duration != nil && *latest.Duration >= 0 {
		s.LatencyMs = *latest.Duration / int64(time.Millisecond)
		s.LatencyAvailable = true
	}
}
func healthState(value any, states map[string]string) string {
	text := strings.ToLower(fmt.Sprint(value))
	if state, ok := states[text]; ok {
		switch state {
		case "ok", "minor", "major", "down", "unknown":
			return state
		default:
			return "unknown"
		}
	}
	if len(states) > 0 {
		return "unknown"
	}
	switch text {
	case "true", "up", "ok", "healthy", "operational", "connected":
		return "ok"
	case "degraded", "maintenance", "partial", "warning":
		return "minor"
	case "false", "down", "error", "unhealthy", "failed", "disconnected":
		return "major"
	}
	return "unknown"
}

// JSON is valid YAML. Gatus merges this generated inventory with config/gatus.yml.
// The runtime file is mode 0600; bearer credentials remain environment references.
func writeGatusDeployments(path string) error {
	endpoints := []map[string]any{}
	// Which provider in the Gatus alerting config receives these checks.
	// Set but blank means no alerts, e.g. on a second copy that would repeat them.
	alerts := gatusAlerts(configured("GATUS_ALERT_TYPE", "slack"))
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			check := d.checkURL()
			if check == "" {
				continue
			}
			conditions := []string{"[STATUS] == 200", "[RESPONSE_TIME] < 3000"}
			endpoint := map[string]any{"name": d.GatusName, "group": d.GatusGroup, "url": strings.ReplaceAll(check, "$", "$$"), "interval": "2m", "conditions": conditions, "alerts": alerts}
			if d.healthURL() != "" && os.Getenv(d.TokenEnv) != "" {
				endpoint["headers"] = map[string]string{"Authorization": "Bearer ${" + d.TokenEnv + "}"}
			}
			if len(d.GatusConditions) > 0 {
				endpoint["conditions"] = d.GatusConditions
			}
			endpoints = append(endpoints, endpoint)
		}
	}
	body, err := json.MarshalIndent(map[string]any{"endpoints": endpoints}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, body, 0600)
}

// gatusAlerts turns a comma-separated provider list into endpoint alerts.
// Gatus drops alerts whose provider is unconfigured, so a list may name both.
func gatusAlerts(types string) []map[string]any {
	alerts := []map[string]any{}
	for _, t := range splitList(types) {
		alerts = append(alerts, map[string]any{"type": t})
	}
	return alerts
}

// Match config/key/key.go in the pinned Gatus v5.37.0 source. This is used
// only before an endpoint result supplies its authoritative key.
func gatusEndpointKey(group, name string) string {
	sanitize := func(value string) string {
		value = strings.TrimSpace(strings.ToLower(value))
		return strings.NewReplacer("/", "-", "_", "-", ".", "-", ",", "-", " ", "-", "#", "-", "+", "-", "&", "-").Replace(value)
	}
	return sanitize(group) + "_" + sanitize(name)
}
func gatusEndpointURL(key string) string { return "/gatus/endpoints/" + url.PathEscape(key) }
