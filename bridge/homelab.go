package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The home lab's services/install.sh writes this inventory after every install,
// update and remove. Dragonfly owns the Gatus checks generated from it.
const (
	homelabGroup  = "Home lab"
	mirrorGroup   = "Dragonfly mirrors"
	homelabSchema = 1
	homelabFile   = "homelab.yml"
)

type homelabInventory struct {
	Schema   int              `json:"schema"`
	Host     string           `json:"host"`
	Network  string           `json:"network"`
	Services []homelabService `json:"services"`
	Checks   []homelabCheck   `json:"checks"`
}
type homelabService struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	URL         string `json:"url"`
	HealthURL   string `json:"healthUrl"`
	Icon        string `json:"icon"` // optional: si:/di:/sh:/mdi: name or URL; defaults to di:<id>
}
type homelabCheck struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Server    string `json:"server"`
	QueryName string `json:"queryName"`
	QueryType string `json:"queryType"`
}

var (
	homelabMu    sync.RWMutex
	homelab      *homelabInventory
	homelabEvery = 30 * time.Second // swapped in tests
	homelabKick  = make(chan struct{}, 1)
)

// kickHomelab asks the watcher to rewrite homelab.yml now, e.g. after a
// container was stopped or started from the dashboard.
func kickHomelab() {
	select {
	case homelabKick <- struct{}{}:
	default:
	}
}

func currentHomelab() *homelabInventory {
	homelabMu.RLock()
	defer homelabMu.RUnlock()
	return homelab
}
func setHomelab(inv *homelabInventory) {
	homelabMu.Lock()
	homelab = inv
	homelabMu.Unlock()
}

// readHomelab tolerates keys it does not know, so the home lab can add fields.
func readHomelab(path string) (*homelabInventory, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var inv homelabInventory
	if err := json.Unmarshal(raw, &inv); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if inv.Schema != homelabSchema {
		return nil, fmt.Errorf("unsupported schema %d (want %d)", inv.Schema, homelabSchema)
	}
	ids := map[string]bool{}
	for _, s := range inv.Services {
		if strings.TrimSpace(s.ID) == "" || ids[s.ID] {
			return nil, fmt.Errorf("invalid or duplicate service %q", s.ID)
		}
		if s.HealthURL != "" && safeURL(s.HealthURL) == "" {
			return nil, fmt.Errorf("service %s: healthUrl must be http(s)", s.ID)
		}
		ids[s.ID] = true
	}
	for _, c := range inv.Checks {
		if strings.TrimSpace(c.ID) == "" || ids[c.ID] {
			return nil, fmt.Errorf("invalid or duplicate check %q", c.ID)
		}
		ids[c.ID] = true
	}
	return &inv, nil
}

// homelabEndpoints mirrors the old home lab Gatus: apps every 2 minutes,
// the internet DNS check every 5 minutes, alerts to Telegram by default.
// Apps stopped from the dashboard have no check until they start again.
func homelabEndpoints(inv *homelabInventory) []map[string]any {
	alerts := gatusAlerts(configured("HOMELAB_ALERT_TYPE", "telegram"))
	stopped := stoppedChecks()
	endpoints := []map[string]any{}
	for _, s := range inv.Services {
		if s.HealthURL == "" || stopped[s.ID] {
			continue
		}
		endpoints = append(endpoints, map[string]any{"name": s.ID, "group": homelabGroup, "url": strings.ReplaceAll(s.HealthURL, "$", "$$"), "interval": "2m", "conditions": []string{"[STATUS] == 200"}, "alerts": alerts})
	}
	for _, c := range inv.Checks {
		if c.Type != "dns" {
			log.Printf("home lab inventory: ignoring check %s of unsupported type %q", c.ID, c.Type)
			continue
		}
		queryType := c.QueryType
		if queryType == "" {
			queryType = "A"
		}
		endpoints = append(endpoints, map[string]any{"name": c.ID, "group": homelabGroup, "url": c.Server, "interval": "5m", "dns": map[string]string{"query-name": c.QueryName, "query-type": queryType}, "conditions": []string{"[DNS_RCODE] == NOERROR"}, "alerts": alerts})
	}
	return endpoints
}

// writeHomelabChecks replaces only the generator's own file, and only when its
// content changes, so Gatus reloads once per real inventory change. A nil
// inventory removes the file. Other *.yml files in the directory are never touched.
func writeHomelabChecks(path string, inv *homelabInventory) (bool, error) {
	if inv == nil {
		err := os.Remove(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	body, err := json.MarshalIndent(map[string]any{"endpoints": homelabEndpoints(inv)}, "", "  ")
	if err != nil {
		return false, err
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, body) {
		return false, nil
	}
	// Gatus loads only *.yml/*.yaml, so it never reads the half-written temporary file.
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, body, 0600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// homelabWatcher reloads the inventory when its modification time or size changes.
type homelabWatcher struct {
	inventory, output string // output "" keeps results for the page without writing checks
	modTime           time.Time
	size              int64
	seen, missing     bool
}

func (w *homelabWatcher) sync() {
	info, err := os.Stat(w.inventory)
	if err != nil {
		if !w.missing {
			log.Printf("home lab inventory %s unavailable: %v; no home lab checks until it appears", w.inventory, err)
		}
		w.missing, w.seen = true, false
		setHomelab(nil)
		w.write(nil)
		return
	}
	if w.seen && info.ModTime().Equal(w.modTime) && info.Size() == w.size {
		return
	}
	w.missing, w.seen, w.modTime, w.size = false, true, info.ModTime(), info.Size()
	inv, err := readHomelab(w.inventory)
	if err != nil {
		// Keep the last good checks rather than dropping them for a bad write.
		log.Printf("home lab inventory %s rejected: %v; keeping previous checks", w.inventory, err)
		return
	}
	setHomelab(inv)
	w.write(inv)
}
func (w *homelabWatcher) write(inv *homelabInventory) {
	if w.output == "" {
		return
	}
	changed, err := writeHomelabChecks(w.output, inv)
	if err != nil {
		log.Printf("home lab checks %s: %v", w.output, err)
	} else if changed && inv != nil {
		paused := ""
		if n := len(stoppedChecks()); n > 0 {
			paused = fmt.Sprintf(" (%d paused: stopped from the dashboard)", n)
		}
		log.Printf("home lab checks updated: %d apps, %d checks%s", len(inv.Services), len(inv.Checks), paused)
	}
}
func (w *homelabWatcher) run(stop <-chan struct{}) {
	t := time.NewTicker(homelabEvery)
	defer t.Stop()
	for {
		w.sync()
		select {
		case <-stop:
			return
		case <-t.C:
		case <-homelabKick:
			// The inventory is unchanged, but which apps are stopped is not.
			if inv := currentHomelab(); inv != nil {
				w.write(inv)
			}
		}
	}
}

// loadOthers lists every Gatus check that is neither Live nor Staging: the home
// lab inventory (including apps without a check), the Dragonfly mirrors and any
// extra checks the user added, grouped by their Gatus group.
func loadOthers(gatus []gatusStatus, inv *homelabInventory) deploymentEnvironment {
	env := deploymentEnvironment{ID: "others", Label: "Others", Services: []deploymentStatus{}, Groups: []deploymentGroup{}}
	owned := map[string]bool{}
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			owned[d.GatusGroup] = true
		}
	}
	find := func(group, name string) *gatusStatus {
		for i := range gatus {
			if gatus[i].Group == group && gatus[i].Name == name {
				return &gatus[i]
			}
		}
		return nil
	}
	used := map[string]bool{}
	// check names the measurement ("HTTP" or "DNS"); empty means the app has none.
	row := func(group, name, label, description, open, icon, check string) deploymentStatus {
		key := gatusEndpointKey(group, name)
		s := deploymentStatus{Kind: "check", Environment: env.ID, Group: group, Dependencies: []serviceStatus{}, serviceStatus: serviceStatus{Name: key, Label: label, IconURL: iconURL(icon), SignIn: open, StatusLabel: "Status", State: "unknown", MeasurementSource: "none", Description: description}}
		if check == "" {
			return s
		}
		s.MeasurementSource = "gatus"
		s.GatusURL = gatusEndpointURL(key)
		if endpoint := find(group, name); endpoint != nil {
			used[group+"\x00"+name] = true
			if endpoint.Key != "" {
				s.GatusURL = gatusEndpointURL(endpoint.Key)
			}
			applyGatusResult(&s.serviceStatus, *endpoint, check)
			if s.MeasuredAt != nil && s.Fresh && description != "" {
				s.Description = description + " · " + s.Description
			}
		}
		s.Status = s.GatusURL
		return s
	}
	if inv != nil {
		stopped := stoppedChecks()
		for _, svc := range inv.Services {
			description, check := svc.Description, "HTTP"
			if svc.HealthURL == "" {
				check = "" // the page shows "No check"
			} else if stopped[svc.ID] {
				check, description = "", "Stopped from the dashboard · checks resume when it starts"
			}
			icon := svc.Icon
			if icon == "" {
				icon = "di:" + svc.ID
			}
			app := row(homelabGroup, svc.ID, svc.ID, description, safeURL(svc.URL), icon, check)
			// Not every app has a dashboard icon; fall back to a generic one.
			app.IconFallback = iconURL("mdi:application-outline")
			env.Services = append(env.Services, app)
		}
		for _, c := range inv.Checks {
			if c.Type != "dns" {
				continue
			}
			env.Services = append(env.Services, row(homelabGroup, c.ID, c.ID, "DNS "+c.QueryName+" via "+c.Server, "", "mdi:web", "DNS"))
		}
	}
	for _, endpoint := range gatus {
		if owned[endpoint.Group] || used[endpoint.Group+"\x00"+endpoint.Name] {
			continue
		}
		open, icon, description, check := "", "mdi:check-network-outline", "Extra Gatus check", "Gatus"
		if endpoint.Group == mirrorGroup {
			open = safeURL(os.Getenv("DF_" + strings.ToUpper(endpoint.Name) + "_URL"))
			icon, description, check = "mdi:mirror", "Dragonfly mirror /ping", "HTTP"
		} else if endpoint.Group == homelabGroup {
			description = "Not in the home lab inventory"
		}
		env.Services = append(env.Services, row(endpoint.Group, endpoint.Name, endpoint.Name, description, open, icon, check))
	}
	seen := map[string]bool{}
	labels := []string{}
	for _, s := range env.Services {
		if !seen[s.Group] {
			seen[s.Group] = true
			labels = append(labels, s.Group)
		}
	}
	rank := func(label string) int {
		switch label {
		case homelabGroup:
			return 0
		case mirrorGroup:
			return 1
		}
		return 2
	}
	sort.SliceStable(labels, func(i, j int) bool {
		if rank(labels[i]) != rank(labels[j]) {
			return rank(labels[i]) < rank(labels[j])
		}
		return rank(labels[i]) == 2 && labels[i] < labels[j]
	})
	for _, label := range labels {
		env.Groups = append(env.Groups, deploymentGroup{Label: label})
	}
	return env
}
