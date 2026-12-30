package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Dragonfly Files (deploy/files, docs/files.md): phone backup and every cloud
// account in one place. The file browser (OpenList, served under /files) is
// reachable only from here, on an internal Docker network; the gateway signs
// each request in as its admin, after the Google login and the Glance password.
// files-sync writes the status shown on the Dev tab to FILES_STATUS_FILE; the
// Files page and its controls are in files_control.go.

const (
	filesTokenTTL   = 12 * time.Hour // OpenList's tokens last 48h
	filesLoginPause = 30 * time.Second
	filesPhoneStale = 7 * 24 * time.Hour
)

type filesProxy struct {
	upstream *url.URL
	password string
	origin   string // PUBLIC_URL's scheme://host: the only Origin that may change anything
	client   *http.Client
	control  *filesControl // files-sync's API, for the Files page; nil until install.sh sets its token
	proxy    *httputil.ReverseProxy

	mu     sync.Mutex
	token  string
	until  time.Time
	failed error // the last sign-in's error, kept until retry: OpenList locks out repeated failures
	retry  time.Time
}

func newFilesProxy(upstream *url.URL, password, origin string) *filesProxy {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	// Big uploads and slow accounts: OpenList answers once the cloud has the file.
	transport.ResponseHeaderTimeout = 5 * time.Minute
	p := httputil.NewSingleHostReverseProxy(upstream)
	p.Transport = transport
	p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "The file browser is unavailable: ./install.sh --status on the server says why", http.StatusBadGateway)
	}
	f := &filesProxy{
		upstream: upstream,
		password: password,
		origin:   origin,
		client:   &http.Client{Timeout: 10 * time.Second},
		proxy:    p,
	}
	p.ModifyResponse = f.noteFileEvent
	return f
}

// adminToken signs in to OpenList with the password install.sh made, and
// remembers the token for a while.
func (f *filesProxy) adminToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && time.Now().Before(f.until) {
		return f.token, nil
	}
	if f.password == "" {
		return "", errors.New("FILES_ADMIN_PASSWORD is not set")
	}
	if f.failed != nil && time.Now().Before(f.retry) {
		return "", f.failed
	}
	token, err := f.signIn(ctx)
	if err != nil {
		if ctx.Err() == nil {
			f.failed, f.retry = err, time.Now().Add(filesLoginPause)
		}
		return "", err
	}
	f.failed = nil
	f.token, f.until = token, time.Now().Add(filesTokenTTL)
	return token, nil
}

func (f *filesProxy) signIn(ctx context.Context) (string, error) {
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": f.password})
	login := f.upstream.JoinPath("/files/api/auth/login")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, login.String(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var reply struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return "", fmt.Errorf("login: %v", err)
	}
	if reply.Code != http.StatusOK || reply.Data.Token == "" {
		return "", fmt.Errorf("login refused: %s", reply.Message)
	}
	return reply.Data.Token, nil
}

// serve is /files/ after the Google login and Glance session checks.
func (f *filesProxy) serve(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		// Every change comes from the browser's own pages, which send their Origin.
		if !fromDashboard(r, f.origin) {
			http.Error(w, "Refused: this request did not come from the dashboard", http.StatusForbidden)
			return
		}
	}
	event := readFileEvent(r)
	r = r.Clone(context.WithValue(r.Context(), fileEventKey{}, event))
	if event != nil {
		r.Header.Del("Accept-Encoding") // the answer is read here
	}
	// The page sends an empty Authorization until someone signs in by hand.
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		if token, err := f.adminToken(r.Context()); err == nil {
			r.Header.Set("Authorization", token)
		} else {
			log.Printf("files: couldn't sign in to the file browser: %v", err)
		}
	}
	f.proxy.ServeHTTP(w, r)
}

func filesFromEnv() *filesProxy {
	raw := safeURL(strings.TrimSpace(os.Getenv("FILES_UPSTREAM")))
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	log.Printf("dashboard gateway: Files (the file browser) at /files/ from %s", u.Host)
	f := newFilesProxy(u, os.Getenv("FILES_ADMIN_PASSWORD"), originOf(os.Getenv("PUBLIC_URL")))
	f.control = filesControlFromEnv()
	return f
}

func filesEnabled() bool { return strings.TrimSpace(os.Getenv("FILES_UPSTREAM")) != "" }

// ── status for the Dev tab ─────────────────────────────────────────

// filesStatus is what files-sync writes (deploy/files/dragonfly_files.py).
type filesStatus struct {
	UpdatedAt string `json:"updatedAt"`
	Config    *struct {
		OK         bool     `json:"ok"`
		Message    string   `json:"message"`
		Library    []string `json:"library"`
		Mirror     []string `json:"mirror"`
		MirrorHour int      `json:"mirrorHour"`
	} `json:"config"`
	Phone *struct {
		Seen      *bool  `json:"seen"`
		UpdatedAt string `json:"updatedAt"`
		Device    string `json:"device"`
		Uploaded  int    `json:"uploaded"`
		Failed    int    `json:"failed"`
		Deleted   int    `json:"deleted"`
		Waiting   int    `json:"waitingToDelete"`
		KeepDays  int    `json:"keepDays"`
		FreeBytes int64  `json:"freeBytes"`
		DeleteOn  bool   `json:"deleteOn"`
		Error     string `json:"error"`
	} `json:"phone"`
	Mirror *struct {
		LastRun string `json:"lastRun"`
		LastOK  string `json:"lastOk"`
		OK      bool   `json:"ok"`
		Message string `json:"message"`
		Note    string `json:"note"`
		Copied  int    `json:"copied"`
		Deleted int    `json:"deleted"`
		Seconds int    `json:"seconds"`
		Halted  string `json:"halted"` // you paused or stopped it
	} `json:"mirror"`
	// Every account as last checked (every six hours, and before each mirror run).
	Accounts *struct {
		CheckedAt string         `json:"checkedAt"`
		List      []filesAccount `json:"list"`
	} `json:"accounts"`
	Health *struct {
		LastRun     string         `json:"lastRun"`
		OK          bool           `json:"ok"`
		Accounts    []filesAccount `json:"accounts"`
		Missing     *int           `json:"mirrorMissing"`
		Differ      *int           `json:"mirrorDiffer"`
		MirrorError string         `json:"mirrorError"`
	} `json:"health"`
	Inbox *struct {
		LastRun   string `json:"lastRun"`
		OK        bool   `json:"ok"`
		Sorted    int    `json:"sorted"`
		Converted int    `json:"converted"`
		Message   string `json:"message"`
	} `json:"inbox"`
	Telegram *struct {
		Enabled   bool   `json:"enabled"`
		LastSaved string `json:"lastSaved"`
		Saved     int    `json:"saved"`
	} `json:"telegram"`
	Browser *struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	} `json:"browser"`
}

type filesAccount struct {
	Name       string  `json:"name"`
	Group      string  `json:"group"`
	Type       string  `json:"type"`
	State      string  `json:"state"` // ok, full, nospace, signin or down
	OK         bool    `json:"ok"`    // in the monthly check's list, which has no state
	Error      string  `json:"error"`
	QuotaError string  `json:"quotaError"`
	Total      float64 `json:"total"`
	Used       float64 `json:"used"`
	Free       float64 `json:"free"`
	CheckedAt  string  `json:"checkedAt"`
}

// filesView is the Dev tab's line about Files: plain values the template shows.
type filesView struct {
	URL       string         `json:"url"`
	State     string         `json:"state"` // ok, warn, bad or waiting
	Summary   string         `json:"summary"`
	UpdatedAt string         `json:"updatedAt,omitempty"`
	Lines     []filesLine    `json:"lines"`
	Spaces    []filesSpace   `json:"spaces"`
	Accounts  []filesAccView `json:"accounts"`
}

// filesLine is one fact: "Phone · last backup 2h ago · 12 uploaded".
type filesLine struct {
	Label string `json:"label"`
	State string `json:"state"`
	Text  string `json:"text"`
	At    string `json:"at,omitempty"` // RFC 3339, shown as "… ago"
}

type filesSpace struct {
	Label string `json:"label"`
	Text  string `json:"text"`
	Bar   int    `json:"bar"`
}

type filesAccView struct {
	Name  string `json:"name"`
	Group string `json:"group"`
	OK    bool   `json:"ok"`
	Text  string `json:"text"`
	Bar   int    `json:"bar"`
}

func readFilesStatus(path string) (*filesStatus, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s filesStatus
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func loadFilesView() *filesView {
	if !filesEnabled() {
		return nil
	}
	s, err := readFilesStatus(envOr("FILES_STATUS_FILE", "/files-state/status.json"))
	if err != nil {
		return &filesView{URL: "/files/", State: "waiting", Summary: "Starting: files-sync hasn't written its status yet", Lines: []filesLine{}, Spaces: []filesSpace{}, Accounts: []filesAccView{}}
	}
	return buildFilesView(s, time.Now())
}

func buildFilesView(s *filesStatus, now time.Time) *filesView {
	v := &filesView{URL: "/files/", State: "ok", UpdatedAt: s.UpdatedAt, Lines: []filesLine{}, Spaces: []filesSpace{}, Accounts: []filesAccView{}}
	worst := func(state, summary string) {
		rank := map[string]int{"ok": 0, "waiting": 1, "warn": 2, "bad": 3}
		if rank[state] > rank[v.State] {
			v.State, v.Summary = state, summary
		}
	}
	if s.Config != nil && !s.Config.OK {
		worst("bad", "Not set up: "+s.Config.Message)
		v.Lines = append(v.Lines, filesLine{Label: "Setup", State: "bad", Text: s.Config.Message + " · run ./install.sh --files on the server"})
	}

	// Phone
	switch p := s.Phone; {
	case p == nil || p.UpdatedAt == "":
		v.Lines = append(v.Lines, filesLine{Label: "Phone", State: "waiting", Text: "No backup yet · on the server: ./install.sh --files-phone"})
		worst("waiting", "Waiting for the phone's first backup")
	default:
		state, parts := "ok", []string{}
		if p.Device != "" {
			parts = append(parts, p.Device)
		}
		parts = append(parts, fmt.Sprintf("%d uploaded last run", p.Uploaded))
		if p.DeleteOn {
			parts = append(parts, fmt.Sprintf("%d removed · %d waiting %d days and a mirror run", p.Deleted, p.Waiting, p.KeepDays))
		} else {
			parts = append(parts, "removing is off")
		}
		if p.FreeBytes > 0 {
			parts = append(parts, formatBytes(p.FreeBytes)+" free on the phone")
		}
		if t, err := time.Parse(time.RFC3339, p.UpdatedAt); err == nil && now.Sub(t) > filesPhoneStale {
			state = "warn"
			worst("warn", fmt.Sprintf("The phone hasn't backed up for %d days", int(now.Sub(t).Hours()/24)))
		}
		if p.Error != "" || p.Failed > 0 {
			state = "warn"
			msg := p.Error
			if msg == "" {
				msg = fmt.Sprintf("%d file(s) didn't upload; tried again next run", p.Failed)
			}
			parts = append(parts, msg)
			worst("warn", "Phone: "+msg)
		}
		v.Lines = append(v.Lines, filesLine{Label: "Phone", State: state, Text: strings.Join(parts, " · "), At: p.UpdatedAt})
	}

	// Mirror
	switch m := s.Mirror; {
	case m == nil:
		hour := 3
		if s.Config != nil {
			hour = s.Config.MirrorHour
		}
		v.Lines = append(v.Lines, filesLine{Label: "Mirror", State: "waiting", Text: fmt.Sprintf("Not synced yet · nightly at %02d:00", hour)})
	case !m.OK && m.Halted != "":
		v.Lines = append(v.Lines, filesLine{Label: "Mirror", State: "waiting", Text: "The last sync was " + m.Message, At: m.LastRun})
	case !m.OK:
		v.Lines = append(v.Lines, filesLine{Label: "Mirror", State: "bad", Text: "Failed: " + m.Message, At: m.LastRun})
		worst("bad", "The mirror failed: "+m.Message)
	default:
		v.Lines = append(v.Lines, filesLine{Label: "Mirror", State: "ok", Text: fmt.Sprintf("Group A copied to group B · %d copied, %d to its trash · %s", m.Copied, m.Deleted, (time.Duration(m.Seconds) * time.Second).String()), At: m.LastRun})
		if m.Note != "" {
			last := &v.Lines[len(v.Lines)-1]
			last.State, last.Text = "warn", last.Text+" · "+m.Note
		}
	}

	// Accounts and space
	var accounts []filesAccount
	checked := ""
	if s.Accounts != nil {
		accounts, checked = s.Accounts.List, s.Accounts.CheckedAt
		for i := range accounts {
			accounts[i].OK = accounts[i].State == "ok" || accounts[i].State == "full"
		}
	} else if s.Health != nil {
		accounts, checked = s.Health.Accounts, s.Health.LastRun
	}
	if len(accounts) > 0 {
		sums := map[string]*[2]float64{}
		attention := []string{}
		for _, a := range accounts {
			av := filesAccView{Name: a.Name, Group: filesGroupLabel(a.Group), OK: a.OK}
			if a.Total > 0 {
				av.Text = fmt.Sprintf("%s of %s", formatBytes(int64(a.Used)), formatBytes(int64(a.Total)))
				av.Bar = percentOf(a.Used, a.Total)
				if sums[a.Group] == nil {
					sums[a.Group] = &[2]float64{}
				}
				sums[a.Group][0] += a.Used
				sums[a.Group][1] += a.Total
			} else if a.OK || a.QuotaError != "" {
				av.Text = "space unknown"
			}
			if a.State == "full" {
				av.Text += " · full: new files go to the group's other accounts"
			}
			if !a.OK {
				attention = append(attention, a.Name)
				av.Text = strings.TrimPrefix(av.Text+" · ", " · ") + a.Error
			}
			v.Accounts = append(v.Accounts, av)
		}
		state, text := "ok", fmt.Sprintf("All %d connected", len(accounts))
		if len(attention) > 0 {
			state = "warn"
			text = fmt.Sprintf("%d of %d connected · the reasons are under Accounts below: %s", len(accounts)-len(attention), len(accounts), strings.Join(attention, ", "))
			if len(attention) == len(accounts) {
				state = "bad"
			}
			worst(state, fmt.Sprintf("%d of %d accounts need attention: %s", len(attention), len(accounts), strings.Join(attention, ", ")))
		}
		if h := s.Health; h != nil && h.Missing != nil && h.Differ != nil {
			text += fmt.Sprintf(" · monthly check of the mirror: %d missing, %d different", *h.Missing, *h.Differ)
			// A sync since then has dealt with it.
			since := s.Mirror != nil && s.Mirror.OK && s.Mirror.LastRun > h.LastRun
			if *h.Missing+*h.Differ > 0 && state == "ok" && !since {
				state = "warn"
				worst("warn", "The mirror differs from the library")
			}
		} else if h != nil && h.MirrorError != "" {
			text += " · mirror check failed: " + h.MirrorError
		}
		v.Lines = append(v.Lines, filesLine{Label: "Accounts", State: state, Text: text, At: checked})
		for _, g := range []string{"library", "mirror"} {
			if sum := sums[g]; sum != nil && sum[1] > 0 {
				v.Spaces = append(v.Spaces, filesSpace{Label: filesGroupLabel(g), Text: fmt.Sprintf("%s of %s used · %s free", formatBytes(int64(sum[0])), formatBytes(int64(sum[1])), formatBytes(int64(sum[1]-sum[0]))), Bar: percentOf(sum[0], sum[1])})
			}
		}
	} else {
		v.Lines = append(v.Lines, filesLine{Label: "Accounts", State: "waiting", Text: "First check of every account is running"})
	}

	// Keep
	keep := []string{}
	if t := s.Telegram; t != nil && t.Enabled {
		keep = append(keep, fmt.Sprintf("Telegram inbox on · %d kept", t.Saved))
	} else {
		keep = append(keep, "Telegram inbox off (./install.sh --telegram)")
	}
	state, at := "ok", ""
	if in := s.Inbox; in != nil {
		at = in.LastRun
		keep = append(keep, fmt.Sprintf("last sort: %d filed, %d WhatsApp chat(s) made readable", in.Sorted, in.Converted))
		if !in.OK {
			state = "warn"
			keep = append(keep, in.Message)
		}
	}
	v.Lines = append(v.Lines, filesLine{Label: "Keep", State: state, Text: strings.Join(keep, " · "), At: at})

	if b := s.Browser; b != nil && !b.OK {
		v.Lines = append(v.Lines, filesLine{Label: "Browser", State: "warn", Text: b.Message})
		worst("warn", "The file browser isn't set up yet: "+b.Message)
	}
	if v.Summary == "" {
		v.Summary = "Backups and mirror are up to date"
	}
	return v
}

func filesGroupLabel(g string) string {
	switch g {
	case "library":
		return "Group A · library"
	case "mirror":
		return "Group B · mirror"
	}
	return "Browse only"
}

func percentOf(used, total float64) int {
	if total <= 0 {
		return 0
	}
	p := int(used/total*100 + 0.5)
	return max(0, min(p, 100))
}
