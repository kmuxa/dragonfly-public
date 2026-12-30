package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

const providerBodyLimit = 8 << 20

// Providers can return large public pages. Keep their timeouts, connection pool
// and body limit separate from private backend health and calendar requests.
var providerClient = &http.Client{
	Timeout: 12 * time.Second,
	Transport: newGuard(&http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 4 * time.Second, ResponseHeaderTimeout: 8 * time.Second,
		MaxConnsPerHost: 4, MaxIdleConnsPerHost: 4, MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second,
	}, false),
}

type providerResponse struct {
	body    []byte
	url     string
	at      time.Time
	latency int64
	err     error
	ready   chan struct{}
}
type providerSources struct {
	mu        sync.Mutex
	responses map[string]*providerResponse
}

func newProviderSources() *providerSources {
	return &providerSources{responses: map[string]*providerResponse{}}
}

// A snapshot owns its sources, so shared feeds (Firebase/FCM, ChatGPT/Codex)
// are fetched once, even when two workers request one at the same time.
func (sources *providerSources) get(raw string) *providerResponse {
	sources.mu.Lock()
	if response, ok := sources.responses[raw]; ok {
		sources.mu.Unlock()
		<-response.ready
		return response
	}
	response := &providerResponse{url: publicSourceURL(raw), ready: make(chan struct{})}
	sources.responses[raw] = response
	sources.mu.Unlock()
	defer close(response.ready)
	start := time.Now()
	defer func() { response.at = time.Now(); response.latency = time.Since(start).Milliseconds() }()
	request, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		response.err = err
		return response
	}
	request.Header.Set("User-Agent", "Dragonfly/1.0 (public service status)")
	request.Header.Set("Accept", "application/json, text/html, application/rss+xml")
	resp, err := providerClient.Do(request)
	if err != nil {
		response.err = err
		return response
	}
	defer resp.Body.Close()
	response.url = publicSourceURL(resp.Request.URL.String())
	if resp.StatusCode != http.StatusOK {
		response.err = fmt.Errorf("HTTP %d", resp.StatusCode)
		return response
	}
	response.body, response.err = io.ReadAll(io.LimitReader(resp.Body, providerBodyLimit+1))
	if len(response.body) > providerBodyLimit {
		response.body = nil
		response.err = fmt.Errorf("response exceeds 8 MiB limit")
	}
	return response
}
func publicSourceURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}
func providerFailure(err error) string {
	var network net.Error
	var syntax *json.SyntaxError
	var field *json.UnmarshalTypeError
	switch {
	case errors.As(err, &network):
		if network.Timeout() {
			return "request timed out"
		}
		return "network or TLS request failed"
	case errors.As(err, &syntax):
		return "malformed JSON"
	case errors.As(err, &field):
		return "invalid JSON field type"
	default:
		return err.Error()
	}
}

type providerEvidence struct{ state, description string }

func evidence(state, description string) (providerEvidence, error) {
	return providerEvidence{state, description}, nil
}
func missingEvidence(reason string) (providerEvidence, error) {
	return providerEvidence{}, errors.New(reason)
}
func worseState(a, b string) string {
	rank := map[string]int{"ok": 0, "minor": 1, "major": 2, "unknown": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}
func explicitState(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "operational", "online", "available", "up", "none", "ok":
		return "ok"
	case "degraded", "degraded performance", "degraded-performance", "partial outage", "partial-outage", "partial_outage", "informational", "minor", "maintenance", "under maintenance", "service_disruption", "disruption":
		return "minor"
	case "outage", "major outage", "major-outage", "major_outage", "unavailable", "offline", "down", "major", "critical", "service_outage":
		return "major"
	default:
		return "unknown"
	}
}

func probeAdapter(s *serviceStatus, p providerConfig, override string, sources *providerSources) {
	s.MeasurementSource = p.Adapter
	base := strings.TrimRight(s.Status, "/")
	targets := []string{}
	if override != "" {
		targets = append(targets, override)
	} else if base != "" {
		switch p.Adapter {
		case "redis":
			targets = append(targets, base+"/data/payload.json")
		case "firebase":
			// The product status link is not the feed root.
			u, _ := url.Parse(base)
			u.Path, u.RawQuery, u.Fragment = "/incidents.json", "", ""
			targets = append(targets, u.String())
		case "astra":
			targets = append(targets, base+"/api/v2/status.json")
		default:
			targets = append(targets, base)
		}
	}
	if p.Adapter == "astra" && base != "" {
		targets = append(targets, base+"/api/v2/summary.json", base)
	}
	failures := []string{}
	for i, target := range targets {
		response := sources.get(target)
		s.MeasuredAt, s.MeasurementURL = &response.at, response.url
		s.Fresh = measurementFresh(s.MeasuredAt, statusCacheTTL)
		var result providerEvidence
		err := response.err
		if err == nil {
			switch p.Adapter {
			case "redis":
				result, err = parseRedis(response.body, time.Now())
			case "firebase":
				result, err = parseFirebase(response.body, p.Product, time.Now())
			case "astra":
				if i == len(targets)-1 && len(targets) > 1 && target == base {
					result, err = parseProviderHTML(response.body, "astra")
				} else {
					var doc map[string]any
					err = json.Unmarshal(response.body, &doc)
					if err == nil {
						state, description, source := parseProviderStatus(doc)
						if source == "" {
							err = errors.New("missing status indicator")
						} else {
							result = providerEvidence{state, description}
						}
					}
				}
			default:
				result, err = parseProviderHTML(response.body, p.Adapter)
			}
		}
		if err == nil {
			s.State, s.Description = result.state, result.description
			s.LatencyAvailable, s.LatencyMs = true, response.latency
			s.Fresh = measurementFresh(s.MeasuredAt, statusCacheTTL)
			if len(failures) > 0 {
				s.Description += " (fallback; " + strings.Join(failures, "; ") + ")"
			}
			if p.Adapter == "azure" && result.state != "ok" {
				supplementAzure(s, response, sources)
			}
			return
		}
		// Keep diagnostics useful without leaking query credentials or transport URLs.
		path := "source"
		if u, e := url.Parse(target); e == nil && u.Path != "" {
			path = u.Path
		}
		failures = append(failures, path+": "+providerFailure(err))
	}
	if len(failures) == 0 {
		s.Description = "No provider status source configured"
	} else {
		s.Description = "Provider status unavailable: " + strings.Join(failures, "; ")
	}
}

type redisComponent struct{ Name, Condition string }
type redisIncident struct {
	Title               string
	Timestamps          map[string]string
	SeveritySlug        string
	ComponentConditions map[string]string
	Components          []redisComponent
}

func parseRedis(raw []byte, checked time.Time) (providerEvidence, error) {
	var doc struct {
		Components []redisComponent
		Conditions map[string]string
		Incidents  []redisIncident
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return providerEvidence{}, err
	}
	if len(doc.Components) == 0 || len(doc.Conditions) == 0 || doc.Incidents == nil {
		return missingEvidence("missing Redis components, conditions or incidents")
	}
	state, descriptions := "ok", []string{}
	conditionState := func(condition string) string {
		if mapped, ok := doc.Conditions[condition]; ok {
			condition = mapped
		}
		return explicitState(condition)
	}
	for _, c := range doc.Components {
		if c.Name == "" {
			return missingEvidence("missing Redis component name")
		}
		if c.Condition != "" {
			state = worseState(state, conditionState(c.Condition))
		}
	}
	for _, incident := range doc.Incidents {
		if resolved := incident.Timestamps["resolved"]; resolved != "" {
			end, err := time.Parse(time.RFC3339, resolved)
			if err != nil {
				return missingEvidence("invalid Redis incident resolution time")
			}
			if !end.After(checked) {
				continue
			}
		}
		start, err := time.Parse(time.RFC3339, incident.Timestamps["started"])
		if err != nil {
			return missingEvidence("missing or invalid Redis incident start")
		}
		if start.After(checked) {
			continue
		} // scheduled maintenance is not current
		current := "minor" // an unresolved incident is at least an advisory
		for _, condition := range incident.ComponentConditions {
			current = worseState(current, conditionState(condition))
		}
		for _, component := range incident.Components {
			if component.Condition != "" {
				current = worseState(current, conditionState(component.Condition))
			}
		}
		switch strings.ToUpper(incident.SeveritySlug) {
		case "SEV0", "SEV1", "CRITICAL", "MAJOR":
			current = worseState(current, "major")
		}
		state = worseState(state, current)
		descriptions = append(descriptions, incident.Title)
	}
	if state == "unknown" {
		return missingEvidence("unsupported Redis component condition")
	}
	description := "No active incidents"
	if len(descriptions) > 0 {
		description = strings.Join(descriptions, "; ")
	} else if state != "ok" {
		description = "Affected Redis components: " + state
	}
	return evidence(state, description)
}

type firebaseIncident struct {
	Begin, End       string
	ExternalDesc     string                  `json:"external_desc"`
	StatusImpact     string                  `json:"status_impact"`
	ServiceKey       string                  `json:"service_key"`
	AffectedProducts []struct{ ID string }   `json:"affected_products"`
	MostRecentUpdate struct{ Status string } `json:"most_recent_update"`
}

func parseFirebase(raw []byte, product string, checked time.Time) (providerEvidence, error) {
	var incidents []firebaseIncident
	if err := json.Unmarshal(raw, &incidents); err != nil {
		return providerEvidence{}, err
	}
	if incidents == nil {
		return missingEvidence("missing Firebase incident list")
	}
	state, descriptions := "ok", []string{}
	for _, incident := range incidents {
		if incident.End != "" {
			end, err := time.Parse(time.RFC3339, incident.End)
			if err != nil {
				return missingEvidence("invalid Firebase incident resolution time")
			}
			if !end.After(checked) {
				continue
			}
		}
		if incident.MostRecentUpdate.Status == "AVAILABLE" {
			continue
		}
		start, err := time.Parse(time.RFC3339, incident.Begin)
		if err != nil {
			return missingEvidence("missing or invalid Firebase incident start")
		}
		if start.After(checked) {
			continue
		}
		if product != "" {
			if incident.ServiceKey == "" && len(incident.AffectedProducts) == 0 {
				return missingEvidence("missing Firebase affected products")
			}
			affected := incident.ServiceKey == product
			for _, p := range incident.AffectedProducts {
				affected = affected || p.ID == product
			}
			if !affected {
				continue
			}
		}
		current := explicitState(incident.StatusImpact)
		if current == "unknown" {
			return missingEvidence("unsupported Firebase incident impact")
		}
		state = worseState(state, current)
		descriptions = append(descriptions, incident.ExternalDesc)
	}
	description := "No active incidents"
	if product != "" {
		description = "No active Cloud Messaging incidents"
	}
	if len(descriptions) > 0 {
		description = strings.Join(descriptions, "; ")
	}
	return evidence(state, description)
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}
func hasClass(n *html.Node, name string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == name {
			return true
		}
	}
	return false
}
func walkHTML(n *html.Node, visit func(*html.Node)) {
	if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style" || n.Data == "template" || n.Data == "noscript") {
		return
	}
	visit(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, visit)
	}
}
func nodeText(n *html.Node) string {
	var text strings.Builder
	walkHTML(n, func(c *html.Node) {
		if c.Type == html.TextNode {
			text.WriteString(c.Data)
			text.WriteByte(' ')
		}
	})
	return strings.Join(strings.Fields(text.String()), " ")
}
func classState(n *html.Node, prefix string) string {
	state := ""
	for _, c := range strings.Fields(attr(n, "class")) {
		if prefix != "" && !strings.HasPrefix(c, prefix) {
			continue
		}
		candidate := explicitState(strings.TrimPrefix(c, prefix))
		if candidate != "unknown" {
			if state == "" {
				state = candidate
			} else {
				state = worseState(state, candidate)
			}
		}
	}
	return state
}
func parseProviderHTML(raw []byte, adapter string) (providerEvidence, error) {
	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return providerEvidence{}, err
	}
	states, descriptions := []string{}, []string{}
	add := func(state, description string) {
		states = append(states, state)
		descriptions = append(descriptions, description)
	}
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch adapter {
		case "astra":
			if hasClass(n, "page-status") {
				state := classState(n, "status-")
				if state == "" {
					state = "unknown"
				}
				add(state, nodeText(n))
			}
		case "bitwarden":
			if hasClass(n, "state-bar") {
				state := classState(n, "")
				if state == "" {
					state = "unknown"
				}
				description := ""
				walkHTML(n, func(c *html.Node) {
					if hasClass(c, "status") {
						description = nodeText(c)
					}
				})
				add(state, description)
			}
		case "filen":
			if strings.HasSuffix(attr(n, "data-url"), "/overview") {
				walkHTML(n, func(c *html.Node) {
					if c.Data == "h1" {
						text := nodeText(c)
						state := "unknown"
						switch strings.ToLower(text) {
						case "all services are online", "all systems operational":
							state = "ok"
						case "some services are degraded", "some services are experiencing issues", "some services are experiencing an incident":
							state = "minor"
						case "some services are offline", "some services are down", "all services are offline", "all services are down", "major outage":
							state = "major"
						case "some services are under maintenance", "under maintenance":
							state = "minor"
						}
						add(state, text)
					}
				})
			}
			if hasClass(n, "section-status-badge") {
				state := explicitState(nodeText(n))
				if state == "unknown" {
					walkHTML(n, func(c *html.Node) {
						if c.Data == "svg" && attr(c, "aria-label") != "" {
							state = explicitState(attr(c, "aria-label"))
						}
					})
				}
				add(state, nodeText(n))
			}
		case "zoho":
			// Only current component rows. History uses tr / h_ IDs, not s_ divs.
			if n.Data == "div" && hasClass(n, "non-group") && strings.HasPrefix(attr(n, "data-id"), "s_") && strings.HasPrefix(strings.TrimSpace(attr(n, "aria-label")), "Zoho Mail") {
				state := ""
				walkHTML(n, func(c *html.Node) {
					if hasClass(c, "status-icon") {
						candidate := classState(c, "icon-status-")
						if candidate != "" {
							if state == "" {
								state = candidate
							} else {
								state = worseState(state, candidate)
							}
						}
					}
				})
				if state == "" {
					state = "unknown"
				}
				add(state, strings.TrimSpace(attr(n, "aria-label")))
			}
		case "azure":
			if n.Data == "table" && attr(n, "data-zone-name") == "current-impact" {
				walkHTML(n, func(c *html.Node) {
					if c.Data == "tr" && hasClass(c, "current-incident") {
						text := nodeText(c)
						if strings.Contains(text, "There are currently no active events.") {
							add("ok", "No active public events")
							return
						}
						state := "minor"
						walkHTML(c, func(cell *html.Node) {
							if hasClass(cell, "bg-red") || hasClass(cell, "bg-critical") {
								state = "major"
							}
						})
						if text == "" {
							state = "unknown"
						}
						add(state, text)
					}
				})
			}
		}
	})
	if len(states) == 0 {
		return missingEvidence("missing current " + adapter + " status evidence")
	}
	state := "ok"
	for _, current := range states {
		state = worseState(state, current)
	}
	if state == "unknown" {
		return missingEvidence("unsupported current " + adapter + " status")
	}
	description := strings.Join(descriptions, "; ")
	if adapter == "zoho" {
		description = "Mail components " + map[string]string{"ok": "operational", "minor": "degraded or under maintenance", "major": "outage"}[state]
	}
	return evidence(state, description)
}

// RSS is detail only: historical feed entries never determine Azure's state.
func supplementAzure(s *serviceStatus, response *providerResponse, sources *providerSources) {
	doc, err := html.Parse(bytes.NewReader(response.body))
	if err != nil {
		return
	}
	feed := ""
	walkHTML(doc, func(n *html.Node) {
		if n.Data == "a" && (hasClass(n, "rss-button-attributes") || attr(n, "type") == "application/rss+xml") {
			feed = attr(n, "href")
		}
	})
	if safeURL(feed) == "" {
		return
	}
	rss := sources.get(feed)
	if rss.err != nil {
		s.Description += "; RSS details unavailable: " + providerFailure(rss.err)
		return
	}
	var channel struct {
		Channel struct {
			Items []struct {
				Title   string `xml:"title"`
				PubDate string `xml:"pubDate"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if xml.Unmarshal(rss.body, &channel) != nil {
		return
	}
	for _, item := range channel.Channel.Items {
		published, err := time.Parse(time.RFC1123Z, item.PubDate)
		if err != nil {
			published, err = time.Parse(time.RFC1123, item.PubDate)
		}
		if err == nil && time.Since(published) >= 0 && time.Since(published) < 24*time.Hour && item.Title != "" {
			s.Description += "; RSS: " + item.Title
			break
		}
	}
}
