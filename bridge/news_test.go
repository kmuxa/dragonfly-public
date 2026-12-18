package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewsRSSAtomAndCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/rss":
			w.Write([]byte(`<rss version="2.0"><channel><item><title>RSS &amp; news</title><link>https://example.com/older</link><pubDate>Thu, 08 Oct 2026 12:00:00 +0000</pubDate></item><item><title>Unsafe</title><link>javascript:alert(1)</link></item></channel></rss>`))
		case "/atom":
			w.Write([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>New announcement</title><link href="https://example.com/new" rel="alternate"/><updated>2026-10-09T12:00:00Z</updated></entry><entry><title>No date</title><link href="https://example.com/undated"/></entry></feed>`))
		default:
			w.Write([]byte(`<html><body>Not a feed</body></html>`))
		}
	}))
	defer srv.Close()
	newsCache = map[string]newsCached{}
	t.Cleanup(func() { newsCache = map[string]newsCached{} })
	sources := []newsSource{{Label: "RSS", Feed: srv.URL + "/rss"}, {Label: "Atom", Feed: srv.URL + "/atom"}, {Label: "Empty", FeedEnv: "SOCIAL_EMPTY_RSS"}, {Label: "Broken", Feed: srv.URL + "/html", FeedEnv: "SVC_BROKEN_NEWS_RSS"}}
	got := loadNews("test", sources)
	if len(got.Items) != 3 || got.Items[0].Source != "Atom" || got.Items[1].Title != "RSS & news" || got.Items[2].PublishedAt != nil {
		t.Fatalf("items: %+v", got.Items)
	}
	if got.Sources[2].Notice == "" || got.Sources[3].Notice == "" {
		t.Fatal("missing setup/error hint")
	}
	loadNews("test", sources)
	if calls.Load() != 3 {
		t.Fatal("news cache not reused")
	}
	c := newsCache["test"]
	c.at = time.Now().Add(-newsCacheTTL)
	newsCache["test"] = c
	loadNews("test", sources)
	if calls.Load() != 6 {
		t.Fatal("news cache did not expire")
	}
}
func TestUnconfiguredSocialMakesNoRequests(t *testing.T) {
	old := monitoring
	monitoring = monitoringConfig{Socials: []socialConfig{{Label: "Sam Altman", FeedEnv: "SOCIAL_SAM_ALTMAN_RSS", Page: "https://x.com/sama"}}}
	t.Cleanup(func() { monitoring = old; newsCache = map[string]newsCached{} })
	newsCache = map[string]newsCached{}
	t.Setenv("SOCIAL_SAM_ALTMAN_RSS", "")
	rec := httptest.NewRecorder()
	handleSocial(rec, httptest.NewRequest("GET", "/social", nil))
	if rec.Code != 200 || len(newsCache["social"].response.Items) != 0 || newsCache["social"].response.Sources[0].Notice == "" {
		t.Fatalf("unconfigured social response: %s", rec.Body.String())
	}
}

func TestSocialReadingLimit(t *testing.T) {
	old := newsCache
	t.Cleanup(func() { newsCache = old })
	items := make([]newsItem, 25)
	newsCache = map[string]newsCached{"social": {at: time.Now(), response: newsResponse{Items: items}}}
	rec := httptest.NewRecorder()
	handleSocial(rec, httptest.NewRequest("GET", "/social", nil))
	var response newsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || len(response.Items) != 10 || len(newsCache["social"].response.Items) != 25 {
		t.Fatal("social must cap the response without mutating the shared snapshot", rec.Body.String())
	}
}

func TestNewsOnlySourcesRetained(t *testing.T) {
	useMonitoring(t)
	newsCache = map[string]newsCached{}
	t.Cleanup(func() { newsCache = map[string]newsCached{} })
	for _, p := range monitoring.Providers {
		t.Setenv("SVC_"+p.ID+"_NEWS_RSS", "") // Offline test of inventory and announcement links.
	}
	for _, category := range []string{"Money", "Everyday", "Hosting & Compute", "Databases"} {
		rec := httptest.NewRecorder()
		handleNews(rec, httptest.NewRequest("GET", "/news?category="+url.QueryEscape(category), nil))
		var body newsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		want := []providerConfig{}
		for _, p := range monitoring.Providers {
			if p.Category == category {
				want = append(want, p)
			}
		}
		if len(body.Sources) != len(want) || len(want) == 0 {
			t.Fatalf("lost news category %s: %s", category, rec.Body.String())
		}
		for i, source := range body.Sources {
			if source.Label != want[i].Label || source.URL != want[i].Announcements {
				t.Fatalf("lost announcement link: %+v", source)
			}
		}
	}
	for _, p := range monitoring.Providers {
		if p.ID == "GMAIL" && (p.Feed != "https://workspaceupdates.googleblog.com/feeds/posts/default?alt=rss" || !p.NewsOnly) {
			t.Fatal("Gmail news feed lost")
		}
	}
}
