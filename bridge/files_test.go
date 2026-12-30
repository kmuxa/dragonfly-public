package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatewayFiles(t *testing.T) {
	glance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/home" && r.Header.Get("Cookie") != "glance=ok" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		io.WriteString(w, "glance "+r.URL.Path)
	}))
	defer glance.Close()
	var logins int
	openlist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files/api/auth/login" {
			logins++
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["username"] != "admin" || body["password"] != "secret" {
				io.WriteString(w, `{"code":400,"message":"password is incorrect"}`)
				return
			}
			io.WriteString(w, `{"code":200,"data":{"token":"tok-1"}}`)
			return
		}
		io.WriteString(w, "openlist "+r.Method+" "+r.URL.RequestURI()+" auth="+r.Header.Get("Authorization"))
	}))
	defer openlist.Close()
	glanceURL, _ := url.Parse(glance.URL)
	openlistURL, _ := url.Parse(openlist.URL)
	files := newFilesProxy(openlistURL, "secret", "https://dash.example.com")
	gateway := newGateway(glanceURL, glanceURL, nil, nil, files)
	do := func(method, path, email, cookie, origin, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if email != "" {
			r.Header.Set("X-Forwarded-Email", email)
		}
		r.Header.Set("Cookie", cookie)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}

	if w := do("GET", "/files/", "", "glance=ok", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("without Google: got %d", w.Code)
	}
	if w := do("GET", "/files/", "me@example.com", "glance=no", "", ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("without the Glance password: got %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := do("GET", "/files", "me@example.com", "glance=ok", "", ""); w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "/files/" {
		t.Fatalf("/files: got %d %q", w.Code, w.Header().Get("Location"))
	}
	// Signed in for you, with the prefix kept (OpenList runs with SITE_URL=/files).
	if w := do("GET", "/files/api/me?x=1", "me@example.com", "glance=ok", "", ""); w.Body.String() != "openlist GET /files/api/me?x=1 auth=tok-1" {
		t.Fatalf("signed-in request: got %d %q", w.Code, w.Body.String())
	}
	// Someone who signed in by hand keeps their own token.
	if w := do("GET", "/files/api/me", "me@example.com", "glance=ok", "", "theirs"); w.Body.String() != "openlist GET /files/api/me auth=theirs" {
		t.Fatalf("own token: got %q", w.Body.String())
	}
	// Changes only from the dashboard's own pages.
	for _, origin := range []string{"", "https://evil.example.com"} {
		if w := do("POST", "/files/api/fs/remove", "me@example.com", "glance=ok", origin, ""); w.Code != http.StatusForbidden {
			t.Fatalf("POST from %q: got %d", origin, w.Code)
		}
	}
	if w := do("POST", "/files/api/fs/remove", "me@example.com", "glance=ok", "https://dash.example.com", ""); w.Body.String() != "openlist POST /files/api/fs/remove auth=tok-1" {
		t.Fatalf("POST from the dashboard: got %d %q", w.Code, w.Body.String())
	}
	if logins != 1 {
		t.Fatalf("the token should be reused; logged in %d times", logins)
	}

	// A wrong password still shows the browser (its own login page), unsigned.
	bad := newGateway(glanceURL, glanceURL, nil, nil, newFilesProxy(openlistURL, "wrong", "https://dash.example.com"))
	r := httptest.NewRequest("GET", "/files/", nil)
	r.Header.Set("X-Forwarded-Email", "me@example.com")
	r.Header.Set("Cookie", "glance=ok")
	w := httptest.NewRecorder()
	bad.ServeHTTP(w, r)
	if w.Body.String() != "openlist GET /files/ auth=" {
		t.Fatalf("wrong password: got %q", w.Body.String())
	}

	// Without FILES_UPSTREAM, /files/ is just a Glance path.
	off := newGateway(glanceURL, glanceURL, nil, nil, nil)
	w = httptest.NewRecorder()
	off.ServeHTTP(w, httptest.NewRequest("GET", "/files/", nil))
	if w.Body.String() != "glance /files/" {
		t.Fatalf("files off: got %q", w.Body.String())
	}
}

func TestFilesView(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	raw := `{
	  "updatedAt": "2026-12-29T11:59:00Z",
	  "config": {"ok": true, "library": ["mega", "koofr"], "mirror": ["gdrive"], "mirrorHour": 3},
	  "phone": {"updatedAt": "2026-12-29T10:00:00Z", "device": "Pixel 9", "uploaded": 12, "deleted": 3, "waitingToDelete": 40, "keepDays": 30, "deleteOn": true, "freeBytes": 5368709120},
	  "mirror": {"lastRun": "2026-12-29T03:00:00Z", "ok": true, "copied": 12, "deleted": 0, "seconds": 95},
	  "health": {"lastRun": "2026-12-01T03:00:00Z", "ok": true, "mirrorMissing": 0, "mirrorDiffer": 0, "accounts": [
	    {"name": "mega", "group": "library", "ok": true, "total": 21474836480, "used": 10737418240},
	    {"name": "koofr", "group": "library", "ok": true, "total": 10737418240, "used": 0},
	    {"name": "gdrive", "group": "mirror", "ok": true, "total": 16106127360, "used": 8053063680}
	  ]},
	  "inbox": {"lastRun": "2026-12-29T11:00:00Z", "ok": true, "sorted": 4, "converted": 1},
	  "telegram": {"enabled": true, "saved": 9}
	}`
	var s filesStatus
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	v := buildFilesView(&s, now)
	if v.State != "ok" || v.Summary != "Backups and mirror are up to date" {
		t.Fatalf("state %q %q", v.State, v.Summary)
	}
	if len(v.Spaces) != 2 || v.Spaces[0].Bar != 33 || !strings.Contains(v.Spaces[0].Text, "10 GiB of 30 GiB") {
		t.Fatalf("spaces %+v", v.Spaces)
	}
	if len(v.Accounts) != 3 || v.Accounts[2].Group != "Group B · mirror" || v.Accounts[0].Bar != 50 {
		t.Fatalf("accounts %+v", v.Accounts)
	}
	phone := v.Lines[0]
	if phone.Label != "Phone" || !strings.Contains(phone.Text, "Pixel 9") || !strings.Contains(phone.Text, "40 waiting 30 days") || phone.At == "" {
		t.Fatalf("phone line %+v", phone)
	}

	// A phone that went quiet, then a failed mirror: the worst one is the summary.
	s.Phone.UpdatedAt = "2026-12-10T10:00:00Z"
	if v = buildFilesView(&s, now); v.State != "warn" || !strings.Contains(v.Summary, "19 days") {
		t.Fatalf("stale phone: %q %q", v.State, v.Summary)
	}
	s.Mirror.OK, s.Mirror.Message = false, "mega: quota exceeded"
	if v = buildFilesView(&s, now); v.State != "bad" || !strings.Contains(v.Summary, "quota exceeded") {
		t.Fatalf("failed mirror: %q %q", v.State, v.Summary)
	}
	s.Health.Accounts[1].OK, s.Health.Accounts[1].Error = false, "couldn't sign in"
	v = buildFilesView(&s, now)
	if v.Accounts[1].OK || !strings.Contains(v.Accounts[1].Text, "couldn't sign in") {
		t.Fatalf("failed account %+v", v.Accounts[1])
	}

	// The accounts as last checked win over the monthly check's list.
	now2 := filesStatus{}
	json.Unmarshal([]byte(`{"accounts": {"checkedAt": "2026-12-29T11:00:00Z", "list": [
	  {"name": "mega", "group": "library", "state": "signin", "error": "needs a fresh 2FA code"},
	  {"name": "koofr", "group": "library", "state": "ok", "total": 10737418240, "used": 0, "free": 10737418240},
	  {"name": "gdrive", "group": "mirror", "state": "full", "total": 1073741824, "used": 1073741824, "free": 0}]},
	  "mirror": {"lastRun": "2026-12-29T03:00:00Z", "ok": true, "note": "without mega (not connected)"},
	  "health": {"lastRun": "2026-12-01T03:00:00Z", "ok": false, "accounts": [{"name": "old"}]}}`), &now2)
	v = buildFilesView(&now2, now)
	if v.State != "warn" || !strings.Contains(v.Summary, "1 of 3 accounts need attention: mega") {
		t.Fatalf("accounts: %q %q", v.State, v.Summary)
	}
	if len(v.Accounts) != 3 || v.Accounts[0].OK || v.Accounts[0].Text != "needs a fresh 2FA code" || !v.Accounts[2].OK || !strings.Contains(v.Accounts[2].Text, "full: new files go") {
		t.Fatalf("accounts %+v", v.Accounts)
	}
	if m := v.Lines[1]; m.State != "warn" || !strings.Contains(m.Text, "without mega") {
		t.Fatalf("mirror note %+v", m)
	}

	// Nothing yet: waiting, with the next step.
	v = buildFilesView(&filesStatus{}, now)
	if v.State != "waiting" || !strings.Contains(v.Lines[0].Text, "--files-phone") {
		t.Fatalf("empty: %q %+v", v.State, v.Lines)
	}
	// Not set up.
	bad := filesStatus{}
	json.Unmarshal([]byte(`{"config": {"ok": false, "message": "files.json names no \"library\" accounts"}}`), &bad)
	if v = buildFilesView(&bad, now); v.State != "bad" || !strings.Contains(v.Summary, "library") {
		t.Fatalf("config: %q %q", v.State, v.Summary)
	}
}

func TestLoadFilesView(t *testing.T) {
	t.Setenv("FILES_UPSTREAM", "")
	if loadFilesView() != nil {
		t.Fatal("Files off: no panel")
	}
	t.Setenv("FILES_UPSTREAM", "http://files-browser:5244")
	t.Setenv("FILES_STATUS_FILE", filepath.Join(t.TempDir(), "missing.json"))
	if v := loadFilesView(); v == nil || v.State != "waiting" {
		t.Fatalf("no status yet: %+v", v)
	}
	path := filepath.Join(t.TempDir(), "status.json")
	os.WriteFile(path, []byte(`{"mirror": {"ok": true, "lastRun": "2026-12-29T03:00:00Z"}}`), 0o644)
	t.Setenv("FILES_STATUS_FILE", path)
	if v := loadFilesView(); v == nil || v.URL != "/files/" || len(v.Lines) == 0 {
		t.Fatalf("status: %+v", v)
	}
}
