package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Monitoring metadata contains environment variable names, never private endpoints.
type monitoringConfig struct {
	Providers    []providerConfig    `json:"providers"`
	Environments []environmentConfig `json:"environments"`
	Socials      []socialConfig      `json:"socials"`
}
type providerConfig struct {
	NewsOnly      bool   `json:"newsOnly"`
	ID            string `json:"id"`
	Label         string `json:"label"`
	Category      string `json:"category"`
	Icon          string `json:"icon"`
	Announcements string `json:"announcements"`
	Feed          string `json:"feed"`
	StatusFormat  string `json:"statusFormat"`
	Adapter       string `json:"adapter,omitempty"`
	Product       string `json:"product,omitempty"`
}
type environmentConfig struct {
	ID          string             `json:"id"`
	Label       string             `json:"label"`
	Deployments []deploymentConfig `json:"deployments"`
}
type dependencyConfig struct {
	ID          string            `json:"id"`
	Label       string            `json:"label"`
	Icon        string            `json:"icon"`
	StatusPath  string            `json:"statusPath"`
	LatencyPath string            `json:"latencyPath"` // milliseconds, only from the backend
	URLEnv      string            `json:"urlEnv"`
	StatusEnv   string            `json:"statusEnv"`
	States      map[string]string `json:"states"` // optional backend value -> ok/minor/major/down/unknown
}
type deploymentConfig struct {
	Kind                 string             `json:"kind"`
	Featured             bool               `json:"featured"` // a backend shown under its own heading on Apps
	ID                   string             `json:"id"`
	Label                string             `json:"label"`
	URL                  string             `json:"url"`
	Icon                 string             `json:"icon"`
	URLEnv               string             `json:"urlEnv"`
	StatusEnv            string             `json:"statusEnv"`
	HealthEnv            string             `json:"healthEnv"`
	TokenEnv             string             `json:"tokenEnv"`
	LegacyURL            string             `json:"legacyURL"`
	LegacyHealth         string             `json:"legacyHealth"`
	LegacyHealthFallback string             `json:"legacyHealthFallback"`
	GatusName            string             `json:"gatusName"`
	GatusGroup           string             `json:"gatusGroup"`
	GatusConditions      []string           `json:"gatusConditions"`
	Dependencies         []dependencyConfig `json:"dependencies"`
}
type socialConfig struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	FeedEnv string `json:"feedEnv"`
	Page    string `json:"page"`
}

var monitoring monitoringConfig
var monitoringClient = &http.Client{Timeout: 3 * time.Second}

func readMonitoring(path string) (monitoringConfig, error) {
	var cfg monitoringConfig
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, err
	}
	seen := map[string]bool{}
	for _, p := range cfg.Providers {
		if p.ID == "" || p.Category == "" || seen[p.ID] {
			return cfg, fmt.Errorf("invalid or duplicate provider %q", p.ID)
		}
		if p.Adapter != "" {
			switch p.Adapter {
			case "redis", "firebase", "astra", "azure", "filen", "bitwarden", "zoho":
			default:
				return cfg, fmt.Errorf("unsupported provider adapter %q", p.Adapter)
			}
		}
		if p.Product != "" && p.Adapter != "firebase" {
			return cfg, fmt.Errorf("product filter requires Firebase adapter: %s", p.ID)
		}
		seen[p.ID] = true
	}
	envs := map[string]bool{}
	for _, env := range cfg.Environments {
		if env.ID == "" || envs[env.ID] {
			return cfg, fmt.Errorf("invalid or duplicate environment %q", env.ID)
		}
		envs[env.ID] = true
		ids := map[string]bool{}
		for _, d := range env.Deployments {
			if d.ID == "" || ids[d.ID] {
				return cfg, fmt.Errorf("invalid or duplicate deployment %s/%s", env.ID, d.ID)
			}
			if d.Kind != "" && d.Kind != "website" && d.Kind != "backend" {
				return cfg, fmt.Errorf("invalid deployment kind %s/%s: %q", env.ID, d.ID, d.Kind)
			}
			ids[d.ID] = true
			children := map[string]bool{}
			for _, child := range d.Dependencies {
				if child.ID == "" || child.StatusPath == "" || children[child.ID] {
					return cfg, fmt.Errorf("invalid dependency %s/%s/%s", env.ID, d.ID, child.ID)
				}
				children[child.ID] = true
			}
		}
	}
	return cfg, nil
}

// An explicit empty variable disables a default or legacy fallback.
func configured(key, fallback string) string {
	if key != "" {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
	}
	return fallback
}
func (d deploymentConfig) kind() string {
	if d.Kind == "" {
		return "website"
	}
	return d.Kind
}
func (d deploymentConfig) openURL() string {
	return safeURL(configured(d.URLEnv, configured(d.LegacyURL, d.URL)))
}
func (d deploymentConfig) healthURL() string {
	return safeURL(configured(d.HealthEnv, configured(d.LegacyHealth, configured(d.LegacyHealthFallback, ""))))
}
func (d deploymentConfig) checkURL() string {
	if u := d.healthURL(); u != "" {
		return u
	}
	return d.openURL()
}
func safeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return raw
}
func fetchJSON(raw, token string, out any) error {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := monitoringClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 2<<20))
	if err := dec.Decode(out); err != nil {
		return err
	}
	// Reject malformed/trailing documents, including truncated oversized responses.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("invalid trailing JSON")
	}
	return nil
}
func jsonPath(doc map[string]any, path string) (any, bool) {
	var value any = doc
	for _, part := range strings.Split(path, ".") {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		value, ok = object[part]
		if !ok {
			return nil, false
		}
	}
	return value, value != nil
}
