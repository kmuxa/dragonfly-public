package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// Only oauth2-proxy can reach this loopback listener. The bridge's private APIs
// remain on 7801; browser routes go to Glance or the prefixed Gatus frontend.
func newGateway(glance, gatus *url.URL) http.Handler {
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
	// Refresh only Home's two snapshots. Validate the existing Glance password
	// session against its lightweight page shell; never bypass that second lock.
	authClient := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	mux.HandleFunc("GET /api/home/snapshots", func(w http.ResponseWriter, r *http.Request) {
		authURL := *glance
		authURL.Path = "/home"
		authURL.RawQuery = ""
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, authURL.String(), nil)
		if err != nil {
			http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
			return
		}
		req.Header.Set("Cookie", r.Header.Get("Cookie"))
		resp, err := authClient.Do(req)
		if err != nil {
			http.Error(w, "Dashboard authorization unavailable", http.StatusServiceUnavailable)
			return
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))
		w.Header().Set("Cache-Control", "no-store")
		if resp.StatusCode != http.StatusOK {
			http.Error(w, "Sign in to refresh Home", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"todo": getTodoSnapshot(), "gse": getGSESnapshot()})
	})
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
		Handler:           newGateway(glance, gatus),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("dashboard gateway listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
