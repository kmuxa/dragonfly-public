package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// Only oauth2-proxy can reach this loopback listener. The bridge's private APIs
// remain on 7801; browser routes go to Glance or the prefixed Gatus frontend.
func newGateway(glance, gatus *url.URL, ctl *containerControl) http.Handler {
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
		writeJSON(w, http.StatusOK, map[string]any{"todo": getTodoSnapshot(), "gse": getGSESnapshot()})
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
			if origin := strings.ToLower(r.Header.Get("Origin")); ctl.origin == "" || origin != ctl.origin {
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
	mux.Handle("/", proxy(glance, ""))
	return mux
}

func serveGateway() {
	glance, _ := url.Parse("http://127.0.0.1:8080")
	gatus, _ := url.Parse("http://127.0.0.1:8082")
	server := &http.Server{
		Addr:              "127.0.0.1:7802",
		Handler:           newGateway(glance, gatus, control),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("dashboard gateway listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
