package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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

// Only oauth2-proxy can reach this loopback listener. The bridge's private APIs
// remain on 7801; browser routes go to Glance, the prefixed Gatus frontend,
// Dozzle at /logs/ when logs is set, and the file browser at /files/ when
// files is set.
func newGateway(glance, gatus, logs *url.URL, ctl *containerControl, files *filesProxy) http.Handler {
	proxy := func(target *url.URL, prefix string) *httputil.ReverseProxy {
		p := httputil.NewSingleHostReverseProxy(target)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		transport.ResponseHeaderTimeout = 15 * time.Second
		p.Transport = transport
		if prefix != "" {
			p.ModifyResponse = func(resp *http.Response) error {
				// Keep upstream same-origin redirects (e.g. /index.html) in Gatus.
				location := resp.Header.Get("Location")
				if len(location) > 0 && location[0] == '/' && (len(location) == 1 || location[1] != '/') {
					resp.Header.Set("Location", prefix+location)
				}
				return nil
			}
		}
		p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
			// Don't expose upstream URLs, request tokens or transport details.
			http.Error(w, "Dashboard upstream unavailable", http.StatusBadGateway)
		}
		return p
	}
	mux := http.NewServeMux()
	// Validate the existing Glance password session against its lightweight
	// page shell; never bypass that second lock.
	authClient := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	session := func(r *http.Request) (bool, error) {
		authURL := *glance
		authURL.Path = "/home"
		authURL.RawQuery = ""
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, authURL.String(), nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Cookie", r.Header.Get("Cookie"))
		resp, err := authClient.Do(req)
		if err != nil {
			return false, err
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))
		return resp.StatusCode == http.StatusOK, nil
	}
	// Refresh only Home's two snapshots.
	mux.HandleFunc("GET /api/home/snapshots", func(w http.ResponseWriter, r *http.Request) {
		ok, err := session(r)
		if err != nil {
			http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !ok {
			http.Error(w, "Sign in to refresh Home", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"todo": getTodoSnapshot(), "gse": getGSESnapshot(), "hero": renderUI("hero", heroData())})
	})
	// Container control: plain HTML forms post here and are sent back
	// to the page they came from. Off (404) without DOCKER_PROXY_URL.
	controlRoute := func(act func(ctx context.Context, r *http.Request) (string, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if ctl == nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			// Forms carry the page's Origin; anything else is a cross-site request.
			if !fromDashboard(r, ctl.origin) {
				http.Error(w, "Refused: this request did not come from the dashboard", http.StatusForbidden)
				return
			}
			ok, err := session(r)
			if err != nil {
				http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
				return
			}
			if !ok {
				http.Error(w, "Sign in to the dashboard first", http.StatusUnauthorized)
				return
			}
			// Finish the action even if the browser or oauth2-proxy gives up waiting.
			message, err := act(context.WithoutCancel(r.Context()), r)
			switch {
			case errors.Is(err, errInvalidAction):
				http.Error(w, "Unknown container or action", http.StatusBadRequest)
				return
			case errors.Is(err, errNotControllable):
				http.Error(w, "That can't be controlled from the dashboard", http.StatusForbidden)
				return
			case errors.Is(err, errNoContainer):
				http.Error(w, "No such container", http.StatusNotFound)
				return
			case err != nil:
				ctl.setFlash(false, "%s", err.Error())
			default:
				ctl.setFlash(true, "%s", message)
			}
			http.Redirect(w, r, ctl.returnPath(r.Header.Get("Referer")), http.StatusSeeOther)
		}
	}
	mux.HandleFunc("POST /api/containers/{name}/{action}", controlRoute(func(ctx context.Context, r *http.Request) (string, error) {
		name, action := r.PathValue("name"), r.PathValue("action")
		message, err := ctl.act(ctx, name, action)
		if err != nil && !errors.Is(err, errInvalidAction) && !errors.Is(err, errNotControllable) && !errors.Is(err, errNoContainer) {
			err = fmt.Errorf("couldn't %s %s: %v", action, name, err)
			log.Print("container control: ", err)
		} else if err == nil {
			log.Printf("container control: %s %s", action, name)
		}
		return message, err
	}))
	// A whole app: each of its parts in turn (apps.go).
	mux.HandleFunc("POST /api/apps/{id}/{action}", controlRoute(func(ctx context.Context, r *http.Request) (string, error) {
		id, action := r.PathValue("id"), r.PathValue("action")
		message, err := ctl.actApp(ctx, id, action)
		logApp(action, id, err)
		if err != nil && !errors.Is(err, errInvalidAction) && !errors.Is(err, errNotControllable) {
			err = fmt.Errorf("couldn't %s %s: %v", action, id, err)
		}
		return message, err
	}))
	// Native services: the host helper acts on the manifest's unit (native.go).
	mux.HandleFunc("POST /api/services/{id}/{action}", controlRoute(func(ctx context.Context, r *http.Request) (string, error) {
		id, action := r.PathValue("id"), r.PathValue("action")
		message, err := ctl.actNative(ctx, id, action)
		if err != nil && !errors.Is(err, errInvalidAction) && !errors.Is(err, errNotControllable) {
			err = fmt.Errorf("couldn't %s %s: %v", action, id, err)
			log.Print("service control: ", err)
		} else if err == nil {
			log.Printf("service control: %s %s", action, id)
		}
		return message, err
	}))
	mux.HandleFunc("POST /api/disk/prune", controlRoute(func(ctx context.Context, _ *http.Request) (string, error) {
		message, err := ctl.prune(ctx)
		if err != nil {
			err = fmt.Errorf("couldn't reclaim disk: %v", err)
			log.Print("container control: ", err)
		} else {
			log.Print("container control: ", message)
		}
		return message, err
	}))
	mux.HandleFunc("/gatus", func(w http.ResponseWriter, r *http.Request) {
		location := "/gatus/"
		if r.URL.RawQuery != "" {
			location += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, location, http.StatusPermanentRedirect)
	})
	mux.Handle("/gatus/", http.StripPrefix("/gatus", proxy(gatus, "/gatus")))
	// Dozzle, run with DOZZLE_AUTH_PROVIDER=forward-proxy and DOZZLE_BASE=/logs,
	// believes whatever Remote-* headers it gets: it must be reachable only from
	// here (an internal Docker network, no published port). Off without LOGS_UPSTREAM.
	if logs != nil {
		logsProxy := proxy(logs, "")
		sessions := &sessionCache{check: session, ttl: 30 * time.Second}
		mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/logs/", http.StatusPermanentRedirect)
		})
		mux.HandleFunc("/logs/", func(w http.ResponseWriter, r *http.Request) {
			// oauth2-proxy sets this from the Google login and drops any copy the browser sent.
			email := strings.TrimSpace(r.Header.Get("X-Forwarded-Email"))
			if email == "" {
				http.Error(w, "Sign in with Google first", http.StatusForbidden)
				return
			}
			ok, err := sessions.ok(r)
			if err != nil {
				http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
				return
			}
			if !ok {
				// Glance asks for its password, then the Logs link works.
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			r = r.Clone(r.Context())
			for name := range r.Header {
				if strings.HasPrefix(http.CanonicalHeaderKey(name), "Remote-") {
					r.Header.Del(name)
				}
			}
			r.Header.Set("Remote-User", email)
			r.Header.Set("Remote-Email", email)
			r.Header.Set("Remote-Name", strings.SplitN(email, "@", 2)[0])
			logsProxy.ServeHTTP(w, r)
		})
	}
	// Dragonfly Files: OpenList, run with SITE_URL=/files on an internal
	// network; the gateway signs each request in as its admin (files.go).
	if files != nil {
		sessions := &sessionCache{check: session, ttl: 30 * time.Second}
		mux.HandleFunc("/files", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/files/", http.StatusPermanentRedirect)
		})
		mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimSpace(r.Header.Get("X-Forwarded-Email")) == "" {
				http.Error(w, "Sign in with Google first", http.StatusForbidden)
				return
			}
			ok, err := sessions.ok(r)
			if err != nil {
				http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
				return
			}
			if !ok {
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			files.serve(w, r)
		})
		// The Files page asks every few seconds: the session check is remembered.
		mux.HandleFunc("GET /api/files/{name}", func(w http.ResponseWriter, r *http.Request) { files.serveControl(w, r, sessions.ok) })
		mux.HandleFunc("POST /api/files/{name}", func(w http.ResponseWriter, r *http.Request) { files.serveControl(w, r, session) })
	}
	pages := proxy(glance, "")
	pages.ModifyResponse = gzipResponse
	// Pages with outside feeds: the last copy at once, the next one behind it (pagecopy.go).
	copies := newPageCopies(glance)
	copySessions := &sessionCache{check: session, ttl: 30 * time.Second}
	mux.HandleFunc("GET /api/pages/{slug}/content/{$}", func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if !drawnHere[slug] && idRE.MatchString(slug) {
			if ok, err := copySessions.ok(r); err == nil && ok {
				copies.serve(w, r, slug)
				return
			}
		}
		pages.ServeHTTP(w, r) // Glance refuses whoever isn't signed in
	})
	mux.Handle("/", pages)
	return mux
}

// fromDashboard: a change must carry the dashboard's own Origin; anything else
// is a cross-site request.
func fromDashboard(r *http.Request, origin string) bool {
	return origin != "" && strings.ToLower(r.Header.Get("Origin")) == origin
}

// sessionCache remembers a passed Glance session check for a short while, so a
// page that loads many files (Dozzle) doesn't ask Glance for each one.
type sessionCache struct {
	check func(*http.Request) (bool, error)
	ttl   time.Duration
	mu    sync.Mutex
	until map[[32]byte]time.Time
}

func (c *sessionCache) ok(r *http.Request) (bool, error) {
	key := sha256.Sum256([]byte(r.Header.Get("Cookie")))
	now := time.Now()
	c.mu.Lock()
	if now.Before(c.until[key]) {
		c.mu.Unlock()
		return true, nil
	}
	c.mu.Unlock()
	ok, err := c.check(r)
	if err != nil || !ok {
		return ok, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.until == nil || len(c.until) > 256 {
		c.until = map[[32]byte]time.Time{}
	}
	c.until[key] = now.Add(c.ttl)
	return true, nil
}

func serveGateway() {
	glance, _ := url.Parse("http://127.0.0.1:8080")
	gatus, _ := url.Parse("http://127.0.0.1:8082")
	var logs *url.URL
	if raw := safeURL(strings.TrimSpace(os.Getenv("LOGS_UPSTREAM"))); raw != "" {
		logs, _ = url.Parse(raw)
		log.Printf("dashboard gateway: Logs (Dozzle) at /logs/ from %s", logs.Host)
	}
	server := &http.Server{
		Addr:              "127.0.0.1:7802",
		Handler:           newGateway(glance, gatus, logs, control, filesFromEnv()),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("dashboard gateway listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
