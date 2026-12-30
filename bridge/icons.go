package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Icons. A service shows, in this order: the icon you gave it, the one known
// for its name or image, its web page's own icon, one guessed from its image
// name, its parent's, and at last its first letter. The browser walks the list
// when a picture doesn't load (dfIcon in config/glance.yml).
type iconView struct {
	Src, Dark string // Dark: a version for dark themes, when the icon is black
	Next      string // the rest of the list, separated by |
	Letter    string
	Flat      bool // one colour: inverted on dark themes
}

// Names and images that dashboard-icons lacks or calls something else. The key
// is a service id or the last part of an image's name.
var knownIcons = map[string]string{
	"adguardhome":         "di:adguard-home",
	"beszel-agent":        "di:beszel",
	"chrome-for-testing":  "di:google-chrome",
	"chrome-libs":         "di:google-chrome",
	"diun":                "sh:diun.png",
	"docker-socket-proxy": "si:docker",
	"dragonfly":           "/assets/logo.svg",
	"dragonfly-files":     "/assets/logo.svg",
	"imgproxy":            "https://imgproxy.net/icon.svg",
	"internet":            "mdi:web",
	"kafka":               "si:apachekafka",
	"mongo":               "di:mongodb",
	"nats":                "si:natsdotio",
	"node":                "di:nodejs",
	"orca":                "https://orca.dev/apple-icon.png",
	"pgvector":            "di:postgresql",
	"postgres":            "di:postgresql",
	"scylla":              "si:scylladb",
	"scylladb":            "si:scylladb",
	"socket-proxy":        "si:docker",
	"t3code":              "sh:t3-code",
}

// Stand-ins that say nothing about a service: anything better wins.
var genericIcons = map[string]bool{"": true, "mdi:web": true, "mdi:server-network": true, "mdi:application-outline": true, "mdi:database": true}

// Black icons that have a light version in the same set.
var lightIcons = map[string]bool{"di:github": true, "di:minio": true, "di:openai": true, "di:tailscale": true, "di:vercel": true}

func flatIcon(url string) bool {
	return strings.Contains(url, "/simple-icons@") || strings.Contains(url, "/@mdi/")
}

// imageName is the last part of an image's name; "" when Docker only gives its
// id, as it does once the tag has moved to a newer build.
func imageName(image string) string {
	if image == "" || strings.HasPrefix(image, "sha256:") {
		return ""
	}
	return path.Base(imageRepo(image))
}

// iconList is every candidate, best first.
func iconList(explicit string, names []string, image, page string, parent []string) []string {
	var out []string
	add := func(spec string) {
		if u := iconURL(spec); u != "" && !contains(out, u) {
			out = append(out, u)
		}
	}
	if !genericIcons[explicit] {
		add(explicit)
	}
	known := func(name string) bool {
		icon, ok := knownIcons[strings.ToLower(name)]
		if ok {
			add(icon)
		}
		return ok
	}
	found := false
	for _, n := range append(append([]string{}, names...), imageName(image)) {
		if n != "" && !found {
			found = known(n)
		}
	}
	if page != "" {
		add(favicons.icon(page))
	}
	if name := imageName(image); name != "" && !found {
		add("di:" + name)
	}
	for _, n := range names {
		if n = strings.ToLower(n); !found && image == "" && idRE.MatchString(n) {
			add("di:" + n)
		}
	}
	for _, u := range parent {
		add(u)
	}
	if len(out) == 0 && explicit != "" && explicit != "mdi:server-network" && explicit != "mdi:application-outline" {
		add(explicit)
	}
	return out
}

func newIcon(list []string, label string) iconView {
	v := iconView{Letter: "?"}
	for _, r := range label {
		v.Letter = strings.ToUpper(string(r))
		break
	}
	if len(list) == 0 {
		return v
	}
	v.Src, v.Next, v.Flat = list[0], strings.Join(list[1:], "|"), flatIcon(list[0])
	for spec := range lightIcons {
		if iconURL(spec) == v.Src {
			v.Dark = strings.TrimSuffix(v.Src, ".svg") + "-light.svg"
		}
	}
	return v
}

// ── A web page's own icon ───────────────────────────────────────

// faviconFinder reads the icon a page names in its <head>. It asks only your
// own sites and services, once a day each whatever the answer, one after the
// other, and remembers when across restarts.
type faviconFinder struct {
	path   string
	client *http.Client
	mu     sync.Mutex
	pages  map[string]favicon // by the page's public address
}

type favicon struct {
	Icon string    `json:"icon"`
	At   time.Time `json:"at"`
}

const faviconEvery = 24 * time.Hour

var favicons = newFaviconFinder("")

func newFaviconFinder(path string) *faviconFinder {
	f := &faviconFinder{path: path, client: &http.Client{Timeout: 8 * time.Second, Transport: newGuard(nil, false)}, pages: map[string]favicon{}}
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if json.Unmarshal(raw, &f.pages) != nil || f.pages == nil {
				f.pages = map[string]favicon{}
			}
		}
	}
	return f
}

func (f *faviconFinder) icon(page string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pages[page].Icon
}

// wanted maps each page to the address to ask: a service on this server is
// asked over its Docker network, where its public name may not resolve.
func wantedFavicons() map[string]string {
	out := map[string]string{}
	for _, e := range monitoring.Environments {
		for _, d := range e.Deployments {
			if u := d.openURL(); u != "" && genericIcons[d.Icon] {
				out[u] = u
			}
		}
	}
	if snap := currentServer(); snap != nil {
		for _, s := range snap.Services {
			_, known := knownIcons[strings.ToLower(s.ID)]
			if s.URL == "" || !genericIcons[s.Icon] || known {
				continue
			}
			out[s.URL] = s.URL
			if u, err := url.Parse(s.HealthURL); err == nil && u.Host != "" && !isLoopback(s.HealthURL) {
				out[s.URL] = u.Scheme + "://" + u.Host + "/"
			}
		}
	}
	return out
}

// look asks for the icons that are due.
func (f *faviconFinder) look(ctx context.Context, wanted map[string]string) {
	pages := make([]string, 0, len(wanted))
	f.mu.Lock()
	for page := range wanted {
		if time.Since(f.pages[page].At) >= faviconEvery {
			pages = append(pages, page)
		}
	}
	f.mu.Unlock()
	sort.Strings(pages)
	for _, page := range pages {
		// Written down before asking, so a crash can't make it ask again.
		f.set(page, "", true)
		if icon := f.fetch(ctx, page, wanted[page]); icon != "" {
			f.set(page, icon, false)
		}
	}
}

func (f *faviconFinder) set(page, icon string, asking bool) {
	f.mu.Lock()
	entry := f.pages[page]
	if asking {
		entry.At = time.Now()
	} else {
		entry.Icon = icon
	}
	f.pages[page] = entry
	body, err := json.Marshal(f.pages)
	f.mu.Unlock()
	if f.path == "" {
		return
	}
	if err == nil {
		err = writeState(f.path, body)
	}
	if err != nil {
		log.Printf("icons: %v", err)
	}
}

func (f *faviconFinder) fetch(ctx context.Context, page, ask string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ask, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "text/html")
	resp, err := f.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	icon := pageIcon(string(body))
	if icon == "" {
		icon = "/favicon.ico" // where browsers look; a letter shows if it isn't there
	}
	u, err := resp.Request.URL.Parse(icon)
	if err != nil {
		return ""
	}
	// Asked over the Docker network: the browser needs the public address.
	if public, err := url.Parse(page); err == nil && u.Host == resp.Request.URL.Host && page != ask {
		u.Scheme, u.Host = public.Scheme, public.Host
	}
	return safeURL(u.String())
}

var (
	linkRE = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	attrRE = regexp.MustCompile(`(?is)\b(rel|href|sizes)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)
)

// pageIcon picks the sharpest icon a page names: an SVG, else the largest.
func pageIcon(html string) string {
	best, score := "", -1
	for _, tag := range linkRE.FindAllString(html, 50) {
		a := map[string]string{}
		for _, m := range attrRE.FindAllStringSubmatch(tag, -1) {
			a[strings.ToLower(m[1])] = m[2] + m[3] + m[4]
		}
		rel := strings.Fields(strings.ToLower(a["rel"]))
		if a["href"] == "" || strings.HasPrefix(a["href"], "data:") || !(contains(rel, "icon") || contains(rel, "apple-touch-icon")) {
			continue
		}
		s := 1
		if contains(rel, "apple-touch-icon") {
			s = 150
		}
		if w, _, ok := strings.Cut(strings.ToLower(a["sizes"]), "x"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(w)); err == nil {
				s = n
			}
		}
		if p, _, _ := strings.Cut(a["href"], "?"); strings.HasSuffix(strings.ToLower(p), ".svg") {
			s = 10000
		}
		if s > score {
			best, score = strings.ReplaceAll(a["href"], "&amp;", "&"), s
		}
	}
	return best
}

func (f *faviconFinder) run() {
	time.Sleep(20 * time.Second) // let the server's services be found first
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		f.look(ctx, wantedFavicons())
		cancel()
		time.Sleep(30 * time.Minute)
	}
}
