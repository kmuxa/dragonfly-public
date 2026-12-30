package main

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The parts of the pages Dragonfly draws itself: Home's first row, the cards of
// Apps and the tiles of Platforms. Glance includes each as an extension widget
// from the private bridge port, so everything here is escaped by html/template.
//
//go:embed ui/*.html
var uiFiles embed.FS

var uiTemplates = template.Must(template.New("ui").Funcs(template.FuncMap{"spark": spark}).ParseFS(uiFiles, "ui/*.html"))

func renderUI(name string, data any) string {
	var b bytes.Buffer
	if err := uiTemplates.ExecuteTemplate(&b, name, data); err != nil {
		log.Printf("ui %s: %v", name, err)
		return `<p class="color-negative">This part of the page couldn't be drawn; Dragonfly's log says why.</p>`
	}
	return b.String()
}

func writeUI(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Widget-Content-Type", "html")
	w.Header().Set("Widget-Content-Frameless", "true")
	w.Write([]byte(renderUI(name, data)))
}

// spark draws a small line chart from numbers only. The values travel along,
// so pointing at it shows them (monitoring.js).
func spark(values []float64, kind string, top float64) template.HTML {
	const w, h = 120.0, 30.0
	if len(values) < 2 {
		return `<span class="df-spark df-spark-empty"></span>`
	}
	for _, v := range values {
		top = max(top, v*1.1)
	}
	if top <= 0 {
		top = 1
	}
	var line, data strings.Builder
	for i, v := range values {
		if i > 0 {
			line.WriteByte(' ')
			data.WriteByte(',')
		}
		fmt.Fprintf(&line, "%.1f,%.1f", float64(i)*w/float64(len(values)-1), h-1.5-max(v, 0)/top*(h-4))
		fmt.Fprintf(&data, "%.4g", v)
	}
	return template.HTML(fmt.Sprintf(`<svg class="df-spark df-spark-%s" viewBox="0 0 120 30" preserveAspectRatio="none" aria-hidden="true" data-values="%s"><path d="M%s L120,30 L0,30Z"/><polyline points="%s"/></svg>`,
		template.HTMLEscapeString(kind), data.String(), line.String(), line.String()))
}

// ── The server: Home's first row and the top of Dev ─────────────

type kpi struct {
	Label, Value, Unit, Note, Kind string
	Spark                          []float64
	Top                            float64
	Bar                            int // a filled bar instead of a chart
	HasBar                         bool
}

func serverKPIs() []kpi {
	r, ok := host.latest()
	if !ok {
		r = host.read()
	}
	past := history.get(hostKey)
	var out []kpi
	if n := len(past.CPU); r.HasCPU || n > 0 {
		cpu := r.CPU
		if !r.HasCPU {
			cpu = past.CPU[n-1]
		}
		out = append(out, kpi{Label: "CPU", Value: fmt.Sprintf("%.1f", cpu), Unit: "%", Note: fmt.Sprintf("%d threads", r.Threads), Kind: "cpu", Spark: past.CPU, Top: 20})
	}
	if r.MemTotal > 0 {
		f := byteFigure(r.MemUsed, "")
		out = append(out, kpi{Label: "RAM", Value: f.Value, Unit: f.Unit, Note: "of " + formatBytes(int64(r.MemTotal)), Kind: "ram", Spark: past.Mem, Top: float64(r.MemTotal)})
	}
	if r.DiskTotal > 0 {
		out = append(out, kpi{Label: "Disk", Value: fmt.Sprintf("%.0f", float64(r.DiskUsed)/float64(r.DiskTotal)*100), Unit: "%",
			Note: formatBytes(int64(r.DiskUsed)) + " of " + formatBytes(int64(r.DiskTotal)), Kind: "disk", Bar: percentBar(float64(r.DiskUsed), float64(r.DiskTotal)), HasBar: true})
	}
	if r.Temp > 0 {
		out = append(out, kpi{Label: "Temperature", Value: fmt.Sprintf("%.0f", r.Temp), Unit: "°C", Note: "processor", Kind: "heat", Spark: past.Temp, Top: 90})
	}
	return out
}

type heroZone struct{ Name, Zone, Time string }

type heroView struct {
	Greeting, Date, Next string
	Zones                []heroZone
	KPIs                 []kpi
	Chips                []chip
}

func greeting(at time.Time) string {
	switch h := at.Hour(); {
	case h < 5:
		return "Good night"
	case h < 12:
		return "Good morning"
	case h < 18:
		return "Good afternoon"
	}
	return "Good evening"
}

// nextEvent is the first of your own events that hasn't started yet.
func nextEvent(at time.Time) string {
	urls := splitList(os.Getenv("ICS_MINE"))
	if len(urls) == 0 {
		return ""
	}
	events, _, err := load("mine", urls, 0)
	if err != nil {
		return ""
	}
	for _, e := range events {
		if !e.Start.After(at) || e.Start.After(at.AddDate(0, 0, 7)) {
			continue
		}
		day := e.Start.Format("Monday")
		if y, m, d := at.Date(); e.Start.Before(time.Date(y, m, d+1, 0, 0, 0, 0, at.Location())) {
			day = "today"
		} else if e.Start.Before(time.Date(y, m, d+2, 0, 0, 0, 0, at.Location())) {
			day = "tomorrow"
		}
		if !e.AllDay {
			day += " " + e.Start.Format("15:04")
		}
		return truncate(e.Title, 60) + ", " + day
	}
	return ""
}

// heroZones reads HOME_CLOCKS, "Europe/London=London,America/New_York=New York".
func heroZones(at time.Time) []heroZone {
	var out []heroZone
	for _, item := range splitList(os.Getenv("HOME_CLOCKS")) {
		zone, name, ok := strings.Cut(item, "=")
		loc, err := time.LoadLocation(strings.TrimSpace(zone))
		if err != nil || strings.TrimSpace(zone) == "" {
			continue
		}
		if !ok {
			name = strings.ReplaceAll(zone[strings.LastIndex(zone, "/")+1:], "_", " ")
		}
		out = append(out, heroZone{Name: strings.TrimSpace(name), Zone: loc.String(), Time: at.In(loc).Format("15:04")})
	}
	return out
}

func heroData() heroView {
	at := now()
	return heroView{Greeting: greeting(at), Date: at.Format("Monday 2 January"), Next: nextEvent(at), Zones: heroZones(at), KPIs: serverKPIs()}
}

func handleHero(w http.ResponseWriter, _ *http.Request) { writeUI(w, "hero", heroData()) }

// ── Cards ───────────────────────────────────────────────────────

type chip struct{ Tone, Text, Link string }
type pill struct{ Tone, Text, Title string }

type actionSet struct {
	Target                       string
	Open, Status, Metrics, Logs  string
	StatusLabel                  string
	Stop, Start, Restart, Reason string // form addresses; Reason: why there are none
	Confirm                      int    // parts that Stop would stop, when more than one
	Control                      bool
}

type usageView struct {
	CPU, RAM figure
	Cap      string
	Past     series
	Top      float64
}

type cardView struct {
	Anchor, Name, Description, Context string
	Icon                               iconView
	Pills                              []pill
	Figures                            []figure
	Usage                              *usageView
	Note                               string
	Parts                              []partView
	PartsLabel                         string
	Image, Digest, FullDigest, Since   string
	Actions                            actionSet
	Checks                             []bool
	Latency                            int64
	HasLatency                         bool
	Tone, State                        string
	Open                               bool // its parts are unfolded
	Wide                               bool // takes the whole row
	Help                               string
}

type partView struct {
	Anchor, Name, Context string
	Icon                  iconView
	CPU, RAM, State, Tone string
	Actions               actionSet
	Main                  bool
}

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// statePill says how a container or unit is doing, in one word.
func statePill(c *rowControl) pill {
	switch {
	case c.State == "paused":
		return pill{Tone: "warn", Text: "Paused"}
	case c.State == "restarting":
		return pill{Tone: "warn", Text: "Restarting"}
	case c.Running:
		return pill{Tone: "ok", Text: "Running"}
	case c.StoppedByYou:
		return pill{Tone: "idle", Text: "Stopped by you"}
	}
	switch c.State {
	case "activating":
		return pill{Tone: "warn", Text: "Starting"}
	case "deactivating":
		return pill{Tone: "warn", Text: "Stopping"}
	case "reloading":
		return pill{Tone: "warn", Text: "Reloading"}
	case "created":
		return pill{Tone: "idle", Text: "Created"}
	case "unknown":
		return pill{Tone: "idle", Text: "Unknown"}
	case "failed":
		return pill{Tone: "bad", Text: "Failed"}
	}
	return pill{Tone: "bad", Text: "Stopped"}
}

// servicePill is statePill, knowing whether it may be off: an app that needn't
// run all the time (no alerts) is off, not down, and so are its parts with it.
func servicePill(c *rowControl, mayBeOff bool) pill {
	switch p := statePill(c); {
	case c.TimedOut:
		return pill{Tone: "idle", Text: "Off", Title: "Stopped by itself after " + orDefault(c.StopAfter, "its time") + " (svc.stop-after)"}
	case !c.Running && !c.StoppedByYou && mayBeOff && (p.Text == "Stopped" || p.Text == "Created"):
		return pill{Tone: "idle", Text: "Off", Title: "Runs only while you need it"}
	default:
		return p
	}
}

func failing(state string) bool { return state == "major" || state == "down" }

func rowActions(d deploymentStatus, target, metrics string) actionSet {
	a := actionSet{Target: target, Open: d.SignIn, Status: d.Status, StatusLabel: orDefault(d.StatusLabel, "Status")}
	c := d.Control
	if c == nil {
		a.Reason = "nothing to control here"
		return a
	}
	a.Logs, a.Control = c.LogsURL, true
	if c.Kind == "container" {
		a.Metrics = metrics
	}
	switch {
	case c.Protected:
		a.Reason = "protected: Dragonfly, the tailnet, DNS or metrics rely on it"
	case c.Running:
		a.Stop, a.Restart = c.Action+"/stop", c.Action+"/restart"
	default:
		a.Start = c.Action + "/start"
	}
	return a
}

func usageOf(c *rowControl, id string) *usageView {
	if c == nil || !c.Running || !c.Measured {
		return nil
	}
	key := c.Name
	if c.Kind == "service" {
		key = nativeMarkTag + id
	}
	limit := "no limit"
	top := 0.0
	if c.MemLimit > 0 {
		limit, top = "of "+formatBytes(int64(c.MemLimit)), float64(c.MemLimit)/3
	}
	return &usageView{CPU: figure{Value: fmt.Sprintf("%.1f", c.CPUPercent), Unit: "%"}, RAM: byteFigure(c.MemUsed, ""), Cap: limit, Past: history.get(key), Top: top}
}

type appsView struct {
	KPIs                  []kpi
	Chips                 []chip
	Flash                 *containerFlash
	ControlError, Problem string
	Groups                []cardGroup
	Disk                  *diskUsage
	DiskAgo               string
	Refreshing            bool // newer figures are on their way: the page asks again soon
}
type cardGroup struct {
	Label string
	Cards []cardView
	Small []cardView // nothing to run or measure: files, checks
	Sites bool
}

// devView turns the Dev rows into cards, one per app.
func devView(resp devResponse, snap *serverSnapshot, checks []gatusStatus) appsView {
	v := appsView{KPIs: serverKPIs(), Flash: resp.Flash, ControlError: resp.ControlError, Disk: resp.Disk}
	if d := resp.Disk; d != nil && d.MeasuredAt != nil {
		v.DiskAgo = shortSpan(time.Since(*d.MeasuredAt))
	}
	rows := map[string]deploymentStatus{}
	for _, d := range resp.Environment.Services {
		rows[d.Name] = d
		if c := d.Control; c != nil && c.Kind == "container" && c.Running && !c.Measured {
			v.Refreshing = true
		}
	}
	var services []serverService
	if snap != nil {
		services = snap.Services
	}
	groups := map[string][]cardView{}
	used := map[string]bool{}
	related := relatedIcons(services)
	fine, total, stopped := 0, 0, 0
	var bad []chip
	for _, app := range groupApps(services) {
		var members []deploymentStatus
		for _, i := range app.all() {
			if d, ok := rows[gatusEndpointKey(services[i].Group, services[i].ID)]; ok {
				d.service = &services[i]
				members = append(members, d)
				used[d.Name] = true
			}
		}
		if len(members) == 0 {
			continue
		}
		card := appCard(members, resp, snap, checks, related)
		groups[members[0].Group] = append(groups[members[0].Group], card)
		total++
		switch card.Tone {
		case "bad", "warn":
			bad = append(bad, chip{Tone: card.Tone, Text: card.Name + ": " + card.State, Link: "#" + card.Anchor})
		case "idle":
			stopped++
		default:
			fine++
		}
	}
	for _, d := range resp.Environment.Services {
		if !used[d.Name] { // your own Gatus checks
			groups[d.Group] = append(groups[d.Group], siteCard(d, "others", "Dev · "+d.Group))
		}
	}
	for _, g := range resp.Environment.Groups {
		cards := groups[g.Label]
		sortCards(cards)
		group := cardGroup{Label: g.Label}
		for _, c := range cards {
			if c.Usage == nil && !c.Actions.Control {
				group.Small = append(group.Small, c)
			} else {
				group.Cards = append(group.Cards, c)
			}
		}
		if len(cards) > 0 {
			v.Groups = append(v.Groups, group)
		}
	}
	if total > 0 {
		v.Chips = append(v.Chips, chip{Tone: "ok", Text: fmt.Sprintf("%d of %d apps fine", fine, total)})
	}
	if len(bad) > 4 {
		bad = append(bad[:4], chip{Tone: "bad", Text: fmt.Sprintf("%d more", len(bad)-4)})
	}
	v.Chips = append(v.Chips, bad...)
	if stopped > 0 {
		v.Chips = append(v.Chips, chip{Tone: "idle", Text: fmt.Sprintf("%d stopped", stopped)})
	}
	if n := len(svcStats.updatedImages(snap)); n > 0 {
		word := "updates"
		if n == 1 {
			word = "update"
		}
		v.Chips = append(v.Chips, chip{Tone: "warn", Text: fmt.Sprintf("%d image %s", n, word)})
	}
	if len(v.Groups) == 0 {
		v.Problem = "No dev checks yet. On a server, ./install.sh turns on discovery; otherwise wait for the first Gatus results."
	}
	return v
}

func sortCards(cards []cardView) {
	for i := 1; i < len(cards); i++ {
		for j := i; j > 0 && strings.ToLower(cards[j].Name) < strings.ToLower(cards[j-1].Name); j-- {
			cards[j], cards[j-1] = cards[j-1], cards[j]
		}
	}
}

func serviceIcons(s serverService, parent []string) []string {
	image := s.Image
	if s.Container == "" {
		image = ""
	}
	return iconList(s.Icon, []string{s.ID, s.Compose}, image, s.URL, parent)
}

// familyName is what related services share: "shop" of shop-web and shop-dev.
func familyName(id string) string {
	first, _, _ := strings.Cut(strings.ToLower(id), "-")
	return first
}

// relatedIcons are the icons of services' own web pages, for the services of
// the same family that have none.
func relatedIcons(services []serverService) map[string]string {
	out := map[string]string{}
	for _, s := range services {
		if icon := favicons.icon(s.URL); s.URL != "" && icon != "" && out[familyName(s.ID)] == "" {
			out[familyName(s.ID)] = icon
		}
	}
	return out
}

func appCard(members []deploymentStatus, resp devResponse, snap *serverSnapshot, checks []gatusStatus, related map[string]string) cardView {
	main := members[0]
	svc := *main.service
	name := displayName(svc, true)
	names := []string{svc.ID, svc.Compose}
	if !svc.Manifest && svc.Project != "" {
		names = append([]string{svc.Project}, names...)
	}
	image := svc.Image
	if svc.Container == "" {
		image = ""
	}
	var family []string
	if icon := related[familyName(names[0])]; icon != "" {
		family = []string{icon}
	}
	icons := iconList(svc.Icon, names, image, svc.URL, family)
	card := cardView{Anchor: "df-service-others-" + main.Name, Name: name, Description: svc.Description, Context: "Apps · Dev · " + main.Group,
		Icon: newIcon(icons, name), Actions: rowActions(main, name, resp.MetricsURL), Tone: "ok", State: "OK"}
	if svc.Description == shortImage(svc.Image) {
		card.Description = "" // the image is on the card already
	}
	c := main.Control
	switch {
	case c != nil:
		p := servicePill(c, !svc.Alert)
		card.Pills = append(card.Pills, p)
		card.Tone, card.State = p.Tone, strings.ToLower(p.Text)
		if c.Protected {
			card.Pills = append(card.Pills, pill{Tone: "idle", Text: "Protected", Title: "Not stopped from the dashboard: Dragonfly, the tailnet, DNS or metrics rely on it"})
		}
	case svc.Check == "" && svc.Container == "":
		card.Pills, card.State = append(card.Pills, pill{Tone: "idle", Text: "Installed"}), "installed"
	case failing(main.State):
		card.Pills = append(card.Pills, pill{Tone: "bad", Text: "Down"})
	case main.State == "ok":
		card.Pills = append(card.Pills, pill{Tone: "ok", Text: "OK"})
	default:
		card.Pills = append(card.Pills, pill{Tone: "idle", Text: "Waiting"})
	}
	if failing(main.State) && (c == nil || c.Running) {
		card.Tone, card.State = "bad", "its check fails"
		if main.Reason != "" {
			card.State += " (" + main.Reason + ")"
		}
		if c != nil {
			card.Pills = append(card.Pills, pill{Tone: "bad", Text: "Check fails", Title: orDefault(main.Reason, "Status says why")})
		}
	}
	up := 0
	outdated := false
	controllable := 0
	for i, m := range members {
		s := *m.service
		if m.Control == nil && s.Container == "" && s.Unit == "" || m.Control != nil && m.Control.Running {
			up++
		}
		if m.Control != nil && !m.Control.Protected {
			controllable++
		}
		outdated = outdated || svcStats.outdated(s.Container)
		if len(members) == 1 {
			break
		}
		part := partView{Name: partName(s), Context: "Apps · Dev · " + name, Icon: newIcon(serviceIcons(s, icons), partName(s)), Actions: rowActions(m, name+" "+partName(s), ""), Main: i == 0, Tone: "ok"}
		if i > 0 {
			part.Anchor = "df-service-others-" + m.Name
		}
		if p := m.Control; p != nil {
			sp := servicePill(p, c != nil && !c.Running && !svc.Alert)
			part.Tone, part.State = sp.Tone, sp.Text
			if p.Measured {
				part.CPU, part.RAM = fmt.Sprintf("%.1f%%", p.CPUPercent), formatBytes(int64(p.MemUsed))
			}
			if s.Unit != "" && snap != nil && snap.Facts != nil {
				if at, err := time.Parse(time.RFC3339, snap.Facts.Services[s.ID].LastRun); err == nil {
					part.RAM = "ran " + clockOrDay(at)
				}
			}
		} else if failing(m.State) {
			part.Tone, part.State = "bad", "Down"
		}
		if failing(m.State) && part.Tone == "ok" {
			part.Tone, part.State = "bad", "Check fails"
		}
		if part.Tone == "bad" && card.Tone == "ok" {
			card.Tone, card.State = "warn", part.Name+" needs a look"
			card.Pills[0] = pill{Tone: "warn", Text: "Partly up", Title: part.Name + ": " + part.State}
		}
		card.Parts = append(card.Parts, part)
	}
	if n := len(card.Parts); n > 0 {
		card.PartsLabel = fmt.Sprintf("%d parts · all fine", n)
		if up < n {
			card.PartsLabel = fmt.Sprintf("%d parts · %d running", n, up)
		} else if card.Tone == "warn" {
			card.PartsLabel = fmt.Sprintf("%d parts · %s", n, card.State)
		}
		card.Open = card.Tone == "warn"
		if controllable > 1 && c != nil && !c.Protected {
			base := "/api/apps/" + url.PathEscape(svc.ID)
			card.Actions.Confirm = controllable
			if c.Running {
				card.Actions.Stop, card.Actions.Restart = base+"/stop", base+"/restart"
			} else {
				card.Actions.Start = base + "/start"
			}
		}
	}
	if c != nil && c.Kind == "container" {
		card.Image, card.FullDigest = imageBase(c.Image), c.Digest
		card.Digest = short(c.Digest)
	} else if svc.Unit != "" {
		_, unit, _ := strings.Cut(svc.Unit, ":")
		card.Image = strings.TrimSuffix(unit, ".service")
	}
	if svc.Version != "" {
		card.Digest, card.FullDigest = svc.Version, svc.Version
	}
	if c != nil && c.Running && c.StartedAt != nil {
		card.Since = "up " + longSpan(time.Since(*c.StartedAt))
		if c.StopAfter != "" {
			card.Since += " · stops after " + c.StopAfter
		}
	}
	var fact *hostFact
	if snap != nil && snap.Facts != nil {
		if f, ok := snap.Facts.Services[svc.ID]; ok {
			fact = &f
		}
	}
	card.Usage = usageOf(c, svc.ID)
	card.Figures = svcStats.of(svc.ID)
	if own := ownFigures(svc, resp, snap, checks); own != nil {
		card.Figures = own
	}
	if len(card.Figures) == 0 {
		card.Figures = commonFigures(main, up, len(card.Parts), fact)
	}
	if imageRepo(svc.Image) == "crazymax/diun" {
		if names := svcStats.updatedImages(snap); len(names) > 0 {
			card.Note = "New: " + strings.Join(names, ", ")
		}
	} else if outdated {
		card.Note = "Update available"
	}
	return card
}

// imageBase is the last part of an image with its tag: "imgproxy:v4".
func imageBase(image string) string {
	if imageName(image) == "" {
		return "image" // only its id is known, which is shown beside it
	}
	image = shortImage(image)
	return image[strings.LastIndex(image, "/")+1:]
}

func partName(s serverService) string {
	if s.Name != "" {
		return s.Name
	}
	if s.Compose != "" {
		return s.Compose
	}
	return s.Label
}

func longSpan(d time.Duration) string {
	plural := func(n int, word string) string {
		if n == 1 {
			return "1 " + word
		}
		return fmt.Sprintf("%d %ss", n, word)
	}
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute")
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour")
	}
	return plural(int(d.Hours()/24), "day")
}

// ownFigures are Dragonfly's, from what it already knows.
func ownFigures(svc serverService, resp devResponse, snap *serverSnapshot, checks []gatusStatus) []figure {
	if resp.Files != nil && svc.ID == "dragonfly-files" {
		good := 0
		for _, a := range resp.Files.Accounts {
			if a.OK {
				good++
			}
		}
		f := figure{Value: fmt.Sprint(good), Unit: fmt.Sprintf("/%d", len(resp.Files.Accounts)), Label: "accounts", Tone: "ok"}
		if good < len(resp.Files.Accounts) {
			f.Tone = "warn"
		}
		out := []figure{f}
		for i, s := range resp.Files.Spaces {
			used, _, ok := strings.Cut(s.Text, " of ")
			value, unit, _ := strings.Cut(used, " ")
			if label := []string{"library", "mirror"}; ok && i < len(label) {
				out = append(out, figure{Value: value, Unit: unit, Label: label[i]})
			}
		}
		return out
	}
	if svc.Project == protectedProject && svc.Compose == "dragonfly" && snap != nil {
		good, all := 0, 0
		for _, g := range checks {
			if results := g.checks(); len(results) > 0 {
				all++
				if results[len(results)-1] {
					good++
				}
			}
		}
		running := 0
		for _, c := range snap.Containers {
			if isRunning(c.State) {
				running++
			}
		}
		f := figure{Value: fmt.Sprint(good), Unit: fmt.Sprintf("/%d", all), Label: "checks OK", Tone: "ok"}
		if good < all {
			f.Tone = "warn"
		}
		version, _, _ := strings.Cut(orDefault(os.Getenv("DRAGONFLY_VERSION"), "—"), " ")
		return []figure{f, {Value: fmt.Sprint(running), Label: "containers"}, {Value: version, Label: "version"}}
	}
	return nil
}

// siteCard shows one address: a website, a backend or a check of your own.
func siteCard(d deploymentStatus, environment, context string) cardView {
	names := []string{d.Label}
	if d.Kind == "backend" { // "ntfy.dev" is ntfy
		first, _, _ := strings.Cut(d.Label, ".")
		names = []string{first, d.Label}
	}
	card := cardView{Anchor: "df-service-" + environment + "-" + d.Name, Name: d.Label, Context: "Apps · " + context, Actions: rowActions(d, d.Label, ""), Checks: d.Checks,
		Latency: d.LatencyMs, HasLatency: d.LatencyAvailable && !failing(d.State)}
	card.Actions.Reason = ""
	card.Tone, card.State = stateWords(d.serviceStatus)
	var icons []string
	if d.Kind == "check" {
		icons = []string{iconURL("mdi:check-network-outline")}
	} else {
		icons = iconList(deploymentIcon(environment, d.Name), names, "", d.SignIn, nil)
	}
	if d.Kind == "website" { // a guess from a domain name is never right
		guess := iconURL("di:" + strings.ToLower(d.Label))
		for i, u := range icons {
			if u == guess {
				icons = append(icons[:i:i], icons[i+1:]...)
				break
			}
		}
	}
	card.Icon = newIcon(icons, d.Label)
	if d.MeasurementSource == "unconfigured" {
		card.Help = d.Description
	}
	if card.Tone == "warn" || card.Tone == "bad" {
		if card.Description = d.Description; d.MeasurementSource == "gatus" {
			card.Description = ""
		}
		if d.Reason != "" {
			card.State += " · " + d.Reason
		}
	}
	down := 0
	page, _, _ := strings.Cut(context, " · ")
	for _, c := range d.Dependencies {
		tone, state := stateWords(c)
		if tone == "bad" || tone == "warn" {
			down++
		}
		part := partView{Anchor: card.Anchor + "-" + c.Name, Name: c.Label, Context: "Apps · " + page + " · " + d.Label + " dependencies", Tone: tone, State: state,
			Icon: newIcon(iconList(dependencyIcon(environment, d.Name, c.Name), []string{c.Name, c.Label}, "", "", nil), c.Label)}
		if c.LatencyAvailable {
			part.RAM = fmt.Sprintf("%d ms", c.LatencyMs)
		}
		card.Parts = append(card.Parts, part)
	}
	if n := len(card.Parts); n > 0 {
		card.PartsLabel = fmt.Sprintf("%d dependencies", n)
		if n == 1 {
			card.PartsLabel = "1 dependency"
		}
		card.Open = down > 0
	}
	return card
}

func deploymentConfigOf(environment, id string) deploymentConfig {
	for _, e := range monitoring.Environments {
		if e.ID == environment {
			for _, d := range e.Deployments {
				if d.ID == id {
					return d
				}
			}
		}
	}
	return deploymentConfig{}
}

func deploymentIcon(environment, id string) string { return deploymentConfigOf(environment, id).Icon }

func dependencyIcon(environment, id, dependency string) string {
	for _, c := range deploymentConfigOf(environment, id).Dependencies {
		if c.ID == dependency {
			return c.Icon
		}
	}
	return ""
}

func stateWords(s serviceStatus) (tone, words string) {
	switch {
	case s.MeasurementSource == "unconfigured":
		return "idle", "Not set up"
	case s.State == "ok":
		return "ok", "OK"
	case s.State == "minor":
		return "warn", "Degraded"
	case failing(s.State):
		return "bad", "Down"
	case s.MeasuredAt != nil && !s.Fresh:
		return "idle", "Stale"
	case s.MeasuredAt == nil && s.MeasurementSource == "gatus":
		return "idle", "Waiting for the first check"
	}
	return "idle", "Unknown"
}

// siteView is Live or Staging: websites, each featured backend, the others.
func siteView(env deploymentEnvironment) appsView {
	var v appsView
	websites, standalone := cardGroup{Label: "Websites", Sites: true}, cardGroup{Label: "Standalone", Sites: true}
	var featured []cardGroup
	counts := map[string]int{}
	for _, d := range env.Services {
		card := siteCard(d, env.ID, env.Label+" · Websites")
		switch {
		case d.Kind == "website":
			websites.Cards = append(websites.Cards, card)
		case d.Featured:
			card = siteCard(d, env.ID, env.Label+" · "+d.Label)
			card.Open, card.Wide = true, true
			featured = append(featured, cardGroup{Label: d.Label, Cards: []cardView{card}, Sites: true})
		default:
			standalone.Cards = append(standalone.Cards, siteCard(d, env.ID, env.Label+" · Standalone"))
		}
		counts[card.Tone]++
	}
	for _, g := range append(append([]cardGroup{websites}, featured...), standalone) {
		if len(g.Cards) > 0 {
			v.Groups = append(v.Groups, g)
		}
	}
	for _, c := range []struct{ tone, one string }{{"ok", "up"}, {"warn", "degraded"}, {"bad", "down"}, {"idle", "not measured"}} {
		if n := counts[c.tone]; n > 0 {
			v.Chips = append(v.Chips, chip{Tone: c.tone, Text: fmt.Sprintf("%d %s", n, c.one)})
		}
	}
	return v
}

func handleApps(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("env")
	if id == "others" {
		resp, gatus, snap := loadDev(r.Context())
		writeUI(w, "apps", devView(resp, snap, gatus))
		return
	}
	list, at, refreshing := cachedDeployments()
	for _, e := range list {
		if e.ID == id {
			v := siteView(e)
			v.Refreshing = refreshing
			writeUI(w, "apps", v)
			return
		}
	}
	if at.IsZero() {
		writeUI(w, "apps", appsView{Problem: "Checking your apps…", Refreshing: true})
		return
	}
	writeUI(w, "apps", appsView{Problem: "Nothing is listed here yet. See docs/monitoring.md."})
}

// ── Platforms ───────────────────────────────────────────────────

type platformView struct {
	Anchor, Name, Context, Link, Status, StatusLabel, Tone, State, Detail, Checked string
	Icon                                                                           iconView
	Latency                                                                        int64
	HasLatency                                                                     bool
}
type platformGroup struct {
	Label string
	Span  int
	Tiles []platformView
}
type platformsView struct {
	Chips      []chip
	Groups     []platformGroup
	Refreshing bool // newer measurements are on their way: the page asks again soon
	Waiting    bool // nothing has been measured yet
}

func providerIcon(name string) string {
	for _, p := range monitoring.Providers {
		if p.ID == name {
			return envOr("SVC_"+strings.ToUpper(name)+"_ICON", p.Icon)
		}
	}
	return envOr("SVC_"+strings.ToUpper(name)+"_ICON", "mdi:cloud-outline")
}

func platforms(services []serviceStatus) platformsView {
	var v platformsView
	counts := map[string]int{}
	for _, s := range services {
		t := platformView{Anchor: "df-provider-" + s.Name, Name: s.Label, Context: "Platforms · " + s.Category, Link: s.SignIn, Status: s.Status, StatusLabel: orDefault(s.StatusLabel, "Status"),
			Icon: newIcon([]string{iconURL(providerIcon(s.Name))}, s.Label), Latency: s.LatencyMs, HasLatency: s.LatencyAvailable, Detail: s.Description}
		reach := s.MeasurementSource == "http-reachability"
		t.Tone, t.State = stateWords(s)
		switch {
		case t.Tone == "ok" && reach:
			t.State = "Reachable"
		case t.Tone == "ok":
			t.State = "All good"
		case t.Tone == "idle" && reach && s.LatencyAvailable:
			t.State = "Reachable, health unknown"
		case s.MeasurementSource != "unconfigured" && t.Tone == "idle":
			t.State = "No status"
		}
		if s.MeasuredAt != nil {
			t.Checked = "Checked " + s.MeasuredAt.Local().Format("15:04")
		}
		counts[t.Tone]++
		if n := len(v.Groups); n == 0 || v.Groups[n-1].Label != s.Category {
			v.Groups = append(v.Groups, platformGroup{Label: s.Category})
		}
		g := &v.Groups[len(v.Groups)-1]
		g.Tiles = append(g.Tiles, t)
		g.Span = min(len(g.Tiles), 5)
	}
	for _, c := range []struct{ tone, text string }{{"ok", "fine"}, {"warn", "degraded"}, {"bad", "down"}, {"idle", "unknown"}} {
		if n := counts[c.tone]; n > 0 {
			v.Chips = append(v.Chips, chip{Tone: c.tone, Text: fmt.Sprintf("%d %s", n, c.text)})
		}
	}
	return v
}

func handlePlatforms(w http.ResponseWriter, _ *http.Request) {
	services, at, refreshing := selectedStatus()
	v := platforms(services)
	v.Refreshing, v.Waiting = refreshing, at.IsZero()
	writeUI(w, "platforms", v)
}
