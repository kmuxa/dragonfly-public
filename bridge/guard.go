package main

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// guard keeps Dragonfly welcome at the services it reads. Whatever the caller's
// schedule, an address that refuses (401, 403, 429) is left alone:
//
//   - with your own sign-in (a token or a private feed), until Dragonfly
//     restarts with a new one, and Telegram tells you once;
//   - without, for an hour, then two, up to a day, or as long as Retry-After asks.
//
// See "External services" in AGENTS.md. Every client that leaves this server
// for something other than your own deployments uses it.
type guard struct {
	base    http.RoundTripper
	private bool // these addresses carry your sign-in even without a header
	mu      sync.Mutex
	blocks  map[string]*guardBlock
}

type guardBlock struct {
	until time.Time // zero: until a restart
	fails int
	code  int
}

const (
	guardFirst = time.Hour
	guardMost  = 24 * time.Hour
)

func newGuard(base http.RoundTripper, private bool) *guard {
	return &guard{base: base, private: private, blocks: map[string]*guardBlock{}}
}

func guardKey(u *url.URL) string { return u.Host + u.Path }

func (g *guard) RoundTrip(r *http.Request) (*http.Response, error) {
	// A limit covers the whole host, a refusal the one address.
	for _, key := range []string{r.URL.Host, guardKey(r.URL)} {
		if code, wait := g.blocked(key); wait != "" {
			return nil, fmt.Errorf("left alone %s after HTTP %d", wait, code)
		}
	}
	base := g.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	key := guardKey(r.URL)
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		g.block(r.URL.Host, resp, false)
	case http.StatusUnauthorized, http.StatusForbidden:
		signedIn := g.private || r.Header.Get("Authorization") != ""
		if g.block(key, resp, signedIn) && signedIn {
			go guardNotify(fmt.Sprintf("⏸ Dragonfly stopped asking %s\n\nWhy: it refused your sign-in (HTTP %d)\n\nNext: put a new token or private link in .env, then run ./install.sh on the server. Nothing is tried again until then.", r.URL.Host, resp.StatusCode))
		}
	default:
		g.mu.Lock()
		if b := g.blocks[key]; b != nil && resp.StatusCode < 400 {
			delete(g.blocks, key)
			delete(g.blocks, r.URL.Host)
		}
		g.mu.Unlock()
	}
	return resp, nil
}

func (g *guard) blocked(key string) (int, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	b := g.blocks[key]
	switch {
	case b == nil:
		return 0, ""
	case b.until.IsZero():
		return b.code, "until Dragonfly restarts"
	case time.Now().Before(b.until):
		return b.code, "until " + b.until.Format("15:04")
	}
	return 0, ""
}

// block reports whether this is news.
func (g *guard) block(key string, resp *http.Response, forGood bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	b := g.blocks[key]
	news := b == nil
	if news {
		b = &guardBlock{}
		g.blocks[key] = b
	}
	b.code = resp.StatusCode
	b.fails++
	if forGood {
		b.until = time.Time{}
	} else {
		wait := min(guardFirst<<min(b.fails-1, 5), guardMost)
		if asked := retryAfter(resp.Header.Get("Retry-After")); asked > wait {
			wait = min(asked, 7*24*time.Hour)
		}
		b.until = time.Now().Add(wait)
	}
	if news {
		log.Printf("guard: %s answered HTTP %d; leaving it alone", resp.Request.URL.Host, resp.StatusCode)
	}
	return news
}

func retryAfter(value string) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && s > 0 {
		return time.Duration(min(s, 7*24*3600)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return time.Until(at)
	}
	return 0
}

// guardNotify sends one Telegram message; swapped in tests.
var guardNotify = func(text string) {
	token, chat := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")), strings.TrimSpace(os.Getenv("TELEGRAM_CHAT_ID"))
	if token == "" || chat == "" {
		return
	}
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.PostForm("https://api.telegram.org/bot"+token+"/sendMessage", url.Values{"chat_id": {chat}, "text": {text}})
	if err != nil {
		log.Print("guard: couldn't send the Telegram message") // the error would show the token
		return
	}
	resp.Body.Close()
}
