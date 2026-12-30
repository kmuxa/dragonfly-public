package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// Apps: the rows of Dev put together. The containers of one Compose project
// are one app, and a service whose manifest or svc.parent label names another
// belongs to it. A service with its own manifest is an app of its own.
type serverApp struct {
	Main  int   // index into the services
	Parts []int // the others, in their own order
}

func (a serverApp) all() []int { return append([]int{a.Main}, a.Parts...) }

// Compose services that are usually the app itself, when nothing says which.
var mainNames = []string{"web", "app", "frontend", "server", "api"}

func groupApps(services []serverService) []serverApp {
	same := func(i, j int) bool { return services[i].Group == services[j].Group }
	named := func(i int, name string) bool {
		s := services[i]
		return strings.EqualFold(s.ID, name) || strings.EqualFold(s.Container, name)
	}
	projects := map[string][]int{}
	for i, s := range services {
		if s.Project != "" && s.Parent == "" {
			key := s.Group + "\x00" + s.Project
			projects[key] = append(projects[key], i)
		}
	}
	mains := map[string]int{}
	for key, members := range projects {
		best, rank := members[0], 100
		for _, i := range members {
			s, r := services[i], 50
			switch {
			case strings.EqualFold(s.ID, s.Project) || strings.EqualFold(s.Compose, s.Project) || strings.EqualFold(s.Container, s.Project):
				r = 0
			case s.Manifest:
				r = 1
			default:
				for n, name := range mainNames {
					if s.Compose == name {
						r = 2 + n
					}
				}
			}
			if r < rank {
				best, rank = i, r
			}
		}
		mains[key] = best
	}
	parent := make([]int, len(services))
	for i, s := range services {
		parent[i] = i
		if s.Parent != "" {
			for j := range services {
				if j != i && same(i, j) && named(j, s.Parent) {
					parent[i] = j
					break
				}
			}
		} else if s.Project != "" && !s.Manifest {
			parent[i] = mains[s.Group+"\x00"+s.Project]
		}
	}
	root := func(i int) int {
		seen := map[int]bool{}
		for parent[i] != i && !seen[i] {
			seen[i] = true
			i = parent[i]
		}
		return i
	}
	index := map[int]int{}
	var out []serverApp
	for i := range services {
		if root(i) == i {
			index[i] = len(out)
			out = append(out, serverApp{Main: i})
		}
	}
	for i := range services {
		if r := root(i); r != i {
			if n, ok := index[r]; ok {
				out[n].Parts = append(out[n].Parts, i)
			} else { // two that name each other: show both
				index[i] = len(out)
				out = append(out, serverApp{Main: i})
			}
		}
	}
	return out
}

// How well-known names are written; others only get a capital.
var displayNames = map[string]string{"t3code": "T3 Code", "imgproxy": "imgproxy", "dragonfly-files": "Dragonfly Files", "chrome-for-testing": "Chrome for Testing", "ntfy": "ntfy"}

func displayName(s serverService, app bool) string {
	id := s.Label
	switch {
	case app && s.App != "":
		return s.App
	case s.Name != "":
		return s.Name
	case app && !s.Manifest && s.Project != "":
		id = s.Project
	}
	if name, ok := displayNames[strings.ToLower(id)]; ok {
		return name
	}
	id = strings.TrimSpace(strings.NewReplacer("-", " ", "_", " ").Replace(id))
	if id == "" {
		return s.ID
	}
	return strings.ToUpper(id[:1]) + id[1:]
}

// startOrder sorts an app's members so that each comes after what it depends
// on; native services come last. Stopping goes the other way round.
func startOrder(services []serverService, members []int) []int {
	byName := map[string]int{}
	for _, i := range members {
		if s := services[i]; s.Compose != "" {
			byName[s.Project+"\x00"+s.Compose] = i
		}
	}
	var out []int
	state := map[int]int{}
	var visit func(i int)
	visit = func(i int) {
		if state[i] != 0 {
			return
		}
		state[i] = 1
		for _, d := range services[i].DependsOn {
			if j, ok := byName[services[i].Project+"\x00"+d]; ok {
				visit(j)
			}
		}
		out = append(out, i)
	}
	sorted := append([]int(nil), members...)
	sort.SliceStable(sorted, func(a, b int) bool { return services[sorted[a]].Container != "" && services[sorted[b]].Container == "" })
	for _, i := range sorted {
		visit(i)
	}
	return out
}

// actApp starts, stops or restarts every part of an app, one at a time. Each
// part goes through the same checks as its own button; a protected app has none.
func (c *containerControl) actApp(ctx context.Context, id, action string) (string, error) {
	if !idRE.MatchString(id) || containerVerbs[action] == "" {
		return "", errInvalidAction
	}
	snap := currentServer()
	if snap == nil {
		return "", errNotControllable
	}
	services := snap.Services
	for _, app := range groupApps(services) {
		main := services[app.Main]
		if main.ID != id {
			continue
		}
		if ct, ok := snap.Containers[main.Container]; ok && main.Container != "" && c.protected(ct.ID, main.Container, ct.Image, ct.Labels) {
			return "", errProtected
		}
		order := startOrder(services, app.all())
		if action == "stop" {
			for a, b := 0, len(order)-1; a < b; a, b = a+1, b-1 {
				order[a], order[b] = order[b], order[a]
			}
		}
		done, name := 0, displayName(main, true)
		for _, i := range order {
			s, err := services[i], error(nil)
			switch {
			case s.Container != "":
				running := isRunning(snap.Containers[s.Container].State)
				if action == "restart" && !running && i != app.Main {
					continue // a part you stopped stays stopped
				}
				_, err = c.act(ctx, s.Container, action)
			case s.Unit != "":
				_, err = c.actNative(ctx, s.ID, action)
			default:
				continue
			}
			if errors.Is(err, errNotControllable) || errors.Is(err, errNoContainer) {
				continue // protected, hidden or gone: left as it is
			}
			if err != nil {
				return "", fmt.Errorf("%s: %v (%d of its parts were %s before that)", s.Label, err, done, containerVerbs[action])
			}
			done++
		}
		if done == 0 {
			return "", errNotControllable
		}
		message := fmt.Sprintf("%s %s", name, containerVerbs[action])
		if done > 1 {
			message += fmt.Sprintf(" · %d parts", done)
		}
		if action == "stop" {
			message += " · its checks pause until you start it"
		}
		return message, nil
	}
	return "", errNotControllable
}

// ── What an app shows about itself ───────────────────────────────

type figure struct {
	Value, Unit, Label string
	Tone               string // "", "ok", "warn" or "bad"
}

func shortSpan(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func clockOrDay(at time.Time) string {
	at = at.Local()
	if time.Since(at) < 20*time.Hour {
		return at.Format("15:04")
	}
	return at.Format("2 Jan")
}

func byteFigure(n uint64, label string) figure {
	value, unit, _ := strings.Cut(formatBytes(int64(n)), " ")
	return figure{Value: value, Unit: unit, Label: label}
}

// commonFigures are for a service without figures of its own.
func commonFigures(main deploymentStatus, up, parts int, fact *hostFact) []figure {
	var out []figure
	if parts > 1 {
		f := figure{Value: fmt.Sprint(up), Unit: fmt.Sprintf("/%d", parts), Label: "parts up", Tone: "ok"}
		if up == 0 {
			f.Tone = "" // off, not broken
		} else if up < parts {
			f.Tone = "warn"
		}
		out = append(out, f)
	}
	svc := main.service
	if svc != nil && (svc.Check == "HTTP" || svc.Check == "DNS") && main.LatencyAvailable && !failing(main.State) {
		out = append(out, figure{Value: fmt.Sprint(main.LatencyMs), Unit: "ms", Label: "response"})
	}
	if fact != nil {
		if at, err := time.Parse(time.RFC3339, fact.LastRun); err == nil {
			out = append(out, figure{Value: clockOrDay(at), Label: "last run"})
			if fact.LastResult == "success" {
				out = append(out, figure{Value: "OK", Label: "result", Tone: "ok"})
			} else if fact.LastResult != "" {
				out = append(out, figure{Value: "Failed", Label: "result", Tone: "bad"})
			}
			return out
		}
		if fact.Size > 0 {
			out = append(out, byteFigure(fact.Size, "on disk"))
		}
	}
	if c := main.Control; c != nil && c.Running {
		if c.StartedAt != nil {
			out = append(out, figure{Value: shortSpan(time.Since(*c.StartedAt)), Label: "uptime"})
		}
		if c.Measured {
			f := figure{Value: fmt.Sprint(c.Restarts), Label: "restarts"}
			if c.Restarts > 0 {
				f.Tone = "warn"
			}
			out = append(out, f)
			if c.Tasks > 0 {
				out = append(out, figure{Value: fmt.Sprint(c.Tasks), Label: "tasks"})
			}
		}
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

func logApp(action, id string, err error) {
	if err != nil {
		log.Printf("app control: couldn't %s %s: %v", action, id, err)
		return
	}
	log.Printf("app control: %s %s", action, id)
}
