package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

// The Files page (config/pages/storage.yml, assets/files.js) shows and controls
// syncing through files-sync's small API (deploy/files/files_control.py), which
// is reachable only from here, on the internal "files" network, with a token.
// The gateway checks the Google login, the dashboard password and, for changes,
// that the request came from the dashboard's own pages.

const filesControlMax = 256 << 10

var (
	filesReads = map[string]bool{"state": true, "activity": true, "trash": true}
	filesDoes  = map[string]bool{"sync": true, "check": true, "stop": true, "pause": true, "resume": true,
		"carry-on": true, "decide": true, "restore": true, "index": true}
)

type filesControl struct {
	base   *url.URL
	token  string
	client *http.Client
}

func filesControlFromEnv() *filesControl {
	u, err := url.Parse(safeURL(strings.TrimSpace(os.Getenv("FILES_CONTROL_URL"))))
	token := strings.TrimSpace(os.Getenv("FILES_CONTROL_TOKEN"))
	if err != nil || u.Host == "" || token == "" {
		return nil
	}
	// The trash is listed on every mirror account, which can take a while.
	return &filesControl{base: u, token: token, client: &http.Client{Timeout: 2 * time.Minute}}
}

func (c *filesControl) do(ctx context.Context, method, name, query string, body io.Reader) (*http.Response, error) {
	target := c.base.JoinPath(name)
	target.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	return c.client.Do(req)
}

func filesMessage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]any{"ok": false, "message": message})
}

// serve answers /api/files/{name}: GET to show, POST to act.
func (f *filesProxy) serveControl(w http.ResponseWriter, r *http.Request, session func(*http.Request) (bool, error)) {
	name := r.PathValue("name")
	post := r.Method == http.MethodPost
	if (post && !filesDoes[name]) || (!post && !filesReads[name]) {
		filesMessage(w, http.StatusNotFound, "Unknown action")
		return
	}
	if post && !fromDashboard(r, f.origin) {
		filesMessage(w, http.StatusForbidden, "Refused: this request did not come from the dashboard")
		return
	}
	ok, err := session(r)
	if err != nil {
		filesMessage(w, http.StatusServiceUnavailable, "Dashboard authorization unavailable")
		return
	}
	if !ok {
		filesMessage(w, http.StatusUnauthorized, "Sign in to the dashboard first")
		return
	}
	if f.control == nil {
		filesMessage(w, http.StatusServiceUnavailable, "Controls aren't set up yet: run ./install.sh on the server")
		return
	}
	// Read first, so it's sent on with its length.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, filesControlMax))
	if err != nil {
		filesMessage(w, http.StatusRequestEntityTooLarge, "That's too much at once")
		return
	}
	resp, err := f.control.do(r.Context(), r.Method, name, r.URL.RawQuery, bytes.NewReader(body))
	if err != nil {
		filesMessage(w, http.StatusBadGateway, "files-sync doesn't answer: is it running? Apps › Dev has its Start button")
		return
	}
	defer resp.Body.Close()
	if post {
		log.Printf("files: %s (%d)", name, resp.StatusCode)
	}
	status := resp.StatusCode
	if status == http.StatusUnauthorized { // our token, not your login
		filesMessage(w, http.StatusBadGateway, "files-sync refused Dragonfly's token: run ./install.sh on the server")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.Copy(w, resp.Body)
}

// ── what you change in the file manager ────────────────────────────

type fileEvent struct {
	Action  string   `json:"action"`
	From    string   `json:"from,omitempty"`
	To      string   `json:"to,omitempty"`
	Names   []string `json:"names,omitempty"`
	NewName string   `json:"newName,omitempty"`
	Count   int      `json:"count,omitempty"`
}

type fileEventKey struct{}

// readFileEvent recognises a change made in the file manager from its request.
// The body is put back for the file manager.
func readFileEvent(r *http.Request) *fileEvent {
	action, ok := strings.CutPrefix(r.URL.Path, "/files/api/fs/")
	if !ok {
		return nil
	}
	if r.Method == http.MethodPut && (action == "put" || action == "form") {
		p, err := url.PathUnescape(r.Header.Get("File-Path"))
		if err != nil || p == "" {
			return nil
		}
		return &fileEvent{Action: "upload", To: path.Dir(path.Clean("/" + p)), Names: []string{path.Base(p)}}
	}
	if r.Method != http.MethodPost || r.Body == nil || r.ContentLength > filesControlMax {
		return nil
	}
	switch action {
	case "mkdir", "rename", "batch_rename", "regex_rename", "move", "recursive_move", "copy", "remove":
	default:
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, filesControlMax+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), r.Body), r.Body}
	if err != nil || len(raw) > filesControlMax {
		return nil
	}
	var b struct {
		Path    string   `json:"path"`
		Name    string   `json:"name"`
		Dir     string   `json:"dir"`
		SrcDir  string   `json:"src_dir"`
		DstDir  string   `json:"dst_dir"`
		Names   []string `json:"names"`
		Renames []struct {
			Src string `json:"src_name"`
			New string `json:"new_name"`
		} `json:"rename_objects"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return nil
	}
	clean := func(p string) string { return path.Clean("/" + p) }
	switch action {
	case "mkdir":
		return &fileEvent{Action: "mkdir", To: path.Dir(clean(b.Path)), Names: []string{path.Base(clean(b.Path))}}
	case "rename":
		return &fileEvent{Action: "rename", From: path.Dir(clean(b.Path)), Names: []string{path.Base(clean(b.Path))}, NewName: b.Name}
	case "batch_rename", "regex_rename":
		e := &fileEvent{Action: "rename", From: clean(b.SrcDir), Count: len(b.Renames)}
		if len(b.Renames) == 1 {
			e.Names, e.NewName = []string{b.Renames[0].Src}, b.Renames[0].New
		}
		return e
	case "move", "recursive_move":
		return &fileEvent{Action: "move", From: clean(b.SrcDir), To: clean(b.DstDir), Names: b.Names}
	case "copy":
		return &fileEvent{Action: "copy", From: clean(b.SrcDir), To: clean(b.DstDir), Names: b.Names}
	}
	return &fileEvent{Action: "remove", From: clean(b.Dir), Names: b.Names}
}

// noteFileEvent tells files-sync about a change once the file manager says it
// worked: it answers HTTP 200 either way, with the outcome in the body.
func (f *filesProxy) noteFileEvent(resp *http.Response) error {
	event, _ := resp.Request.Context().Value(fileEventKey{}).(*fileEvent)
	if event == nil || resp.StatusCode != http.StatusOK || f.control == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
	if err != nil {
		return nil
	}
	var reply struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Code != http.StatusOK {
		return nil
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := f.control.send(ctx, event); err != nil {
			log.Printf("files: couldn't note a change: %v", err)
		}
	}()
	return nil
}

func (c *filesControl) send(ctx context.Context, event *fileEvent) error {
	if len(event.Names) > 100 {
		event.Count, event.Names = len(event.Names), event.Names[:100]
	}
	body, _ := json.Marshal(event)
	resp, err := c.do(ctx, http.MethodPost, "event", "", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
