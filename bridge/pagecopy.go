package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Glance answers for a page only when all of its widgets are up to date, so
// every feed whose cache ran out holds the whole page up. The gateway keeps the
// last copy of each such page: it is shown at once, while one new copy is made
// behind it (home-refresh.js puts that in place). Nothing is asked for unless
// someone opens the page, exactly as before.
type pageCopies struct {
	base   *url.URL
	client *http.Client
	mu     sync.Mutex
	pages  map[string]*lastGood[pageCopy]
}

type pageCopy struct {
	body []byte
	made time.Time // when Glance made it; an older one is kept when a new one fails
	err  error
}

const (
	copyFresh = time.Minute      // a copy this young is shown as it is
	copyWait  = 90 * time.Second // for the first copy, and for "?fresh"
	copyLimit = 8 << 20
)

// Pages the bridge draws from its own memory answer at once: no copies.
var drawnHere = map[string]bool{"apps": true, "platforms": true, "storage": true}

func newPageCopies(base *url.URL) *pageCopies {
	return &pageCopies{base: base, client: &http.Client{Timeout: copyWait, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, pages: map[string]*lastGood[pageCopy]{}}
}

func (p *pageCopies) page(slug string) *lastGood[pageCopy] {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pages[slug] == nil {
		p.pages[slug] = &lastGood[pageCopy]{}
	}
	return p.pages[slug]
}

func (p *pageCopies) fetch(slug, cookie string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), copyWait)
	defer cancel()
	u := *p.base
	u.Path, u.RawQuery = "/api/pages/"+slug+"/content/", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", cookie)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, copyLimit+1))
	if err == nil && len(body) > copyLimit {
		err = fmt.Errorf("the page is too large")
	}
	return body, err
}

// serve answers a signed-in reader. The caller has checked the session.
func (p *pageCopies) serve(w http.ResponseWriter, r *http.Request, slug string) {
	page, cookie := p.page(slug), r.Header.Get("Cookie")
	after := time.Duration(0)
	if r.URL.Query().Has("fresh") {
		after = copyWait
	}
	var last pageCopy
	last, _, _ = page.get(copyFresh, copyWait, after, func() pageCopy {
		body, err := p.fetch(slug, cookie)
		if err != nil {
			page.mu.Lock()
			old := page.value
			page.mu.Unlock()
			return pageCopy{body: old.body, made: old.made, err: err}
		}
		return pageCopy{body: body, made: time.Now()}
	})
	if last.body == nil || after > 0 && last.err != nil {
		if last.body == nil {
			page.forget() // the next visit tries again at once
		}
		http.Error(w, "Dashboard upstream unavailable", http.StatusBadGateway)
		return
	}
	body := last.body
	if after == 0 && time.Since(last.made) >= copyFresh {
		body = append(bytes.Clone(body), fmt.Sprintf(`<div hidden data-df-copy="%s"></div>`, last.made.UTC().Format(time.RFC3339))...)
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	if packed := gzipped(r, body); packed != nil {
		h.Set("Content-Encoding", "gzip")
		body = packed
	}
	h.Add("Vary", "Accept-Encoding")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
}

// forget drops a value, unless a refresh is running.
func (c *lastGood[T]) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil {
		c.at = time.Time{}
	}
}

// ── Compression: pages are mostly repeated markup, a tenth of the size packed ──

const gzipLeast = 1024

// gzipped is body packed, or nil when the browser doesn't take it or it isn't worth it.
func gzipped(r *http.Request, body []byte) []byte {
	if len(body) < gzipLeast || !acceptsGzip(r) {
		return nil
	}
	var b bytes.Buffer
	z, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	z.Write(body)
	if z.Close() != nil || b.Len() >= len(body) {
		return nil
	}
	return b.Bytes()
}

func acceptsGzip(r *http.Request) bool {
	for _, item := range splitList(r.Header.Get("Accept-Encoding")) {
		name, q, _ := strings.Cut(item, ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			q = strings.ReplaceAll(q, " ", "")
			return q != "q=0" && q != "q=0.0" && q != "q=0.00" && q != "q=0.000"
		}
	}
	return false
}

// gzipResponse packs a whole text answer of Glance; anything else passes as it is.
func gzipResponse(resp *http.Response) error {
	kind, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	switch strings.TrimSpace(kind) {
	case "text/html", "text/css", "text/javascript", "application/javascript", "application/json", "application/manifest+json", "image/svg+xml", "text/plain":
	default:
		return nil
	}
	resp.Header.Add("Vary", "Accept-Encoding")
	if resp.StatusCode != http.StatusOK || resp.Request.Method != http.MethodGet || resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > copyLimit || !acceptsGzip(resp.Request) {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, copyLimit+1))
	if err != nil {
		return err
	}
	if len(body) > copyLimit { // longer than it said: pass on what was read, then the rest
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		return nil
	}
	resp.Body.Close()
	if packed := gzipped(resp.Request, body); packed != nil {
		body = packed
		resp.Header.Set("Content-Encoding", "gzip")
		resp.Header.Del("Accept-Ranges")
		if tag := resp.Header.Get("ETag"); tag != "" && !strings.HasPrefix(tag, "W/") {
			resp.Header.Set("ETag", "W/"+tag)
		}
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}
