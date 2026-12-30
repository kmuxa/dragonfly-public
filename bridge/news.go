package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const newsCacheTTL = 3 * time.Hour

var newsClient = &http.Client{Timeout: 3 * time.Second, Transport: newGuard(nil, false)}

type newsItem struct {
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	Source      string     `json:"source"`
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
}
type newsSource struct {
	Label   string `json:"label"`
	URL     string `json:"url"`
	Feed    string `json:"-"`
	FeedEnv string `json:"feedEnv"`
	Notice  string `json:"notice"`
}
type newsResponse struct {
	Items   []newsItem   `json:"items"`
	Sources []newsSource `json:"sources"`
}
type newsCached struct {
	at       time.Time
	response newsResponse
}

var newsMu sync.Mutex
var newsCache = map[string]newsCached{}
var newsLocks = map[string]*sync.Mutex{}

func handleNews(w http.ResponseWriter, r *http.Request) {
	category := r.URL.Query().Get("category")
	sources := []newsSource{}
	for _, p := range monitoring.Providers {
		if !strings.EqualFold(p.Category, category) {
			continue
		}
		key := "SVC_" + p.ID + "_NEWS_RSS"
		sources = append(sources, newsSource{Label: p.Label, URL: safeURL(configured("SVC_"+p.ID+"_NEWS_URL", p.Announcements)), Feed: safeURL(configured(key, p.Feed)), FeedEnv: key})
	}
	writeJSON(w, http.StatusOK, loadNews("news:"+strings.ToLower(category), sources))
}
func handleSocial(w http.ResponseWriter, _ *http.Request) {
	sources := []newsSource{}
	for _, s := range monitoring.Socials {
		sources = append(sources, newsSource{Label: s.Label, URL: s.Page, Feed: safeURL(os.Getenv(s.FeedEnv)), FeedEnv: s.FeedEnv})
	}
	result := loadNews("social", sources)
	if len(result.Items) > 10 {
		result.Items = result.Items[:10]
	}
	writeJSON(w, http.StatusOK, result)
}
func loadNews(key string, sources []newsSource) newsResponse {
	// Coalesce requests per category without blocking other categories behind a slow feed.
	newsMu.Lock()
	lock := newsLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		newsLocks[key] = lock
	}
	newsMu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	newsMu.Lock()
	cached, ok := newsCache[key]
	newsMu.Unlock()
	if ok && time.Since(cached.at) < newsCacheTTL {
		return cached.response
	}
	result := newsResponse{Items: []newsItem{}, Sources: sources}
	batches := make([][]newsItem, len(sources))
	var wg sync.WaitGroup
	for i, source := range sources {
		if source.Feed == "" {
			result.Sources[i].Notice = "Set " + source.FeedEnv + " to follow this source via RSS."
			continue
		}
		wg.Add(1)
		go func(i int, source newsSource) {
			defer wg.Done()
			items, err := fetchNews(source.Feed, source.Label)
			if err != nil {
				result.Sources[i].Notice = "Feed unavailable; open announcements or set " + source.FeedEnv + "."
				return
			}
			batches[i] = items
		}(i, source)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, batch := range batches {
		for _, item := range batch {
			if seen[item.URL] {
				continue
			}
			seen[item.URL] = true
			result.Items = append(result.Items, item)
		}
	}
	sort.SliceStable(result.Items, func(i, j int) bool {
		a, b := result.Items[i].PublishedAt, result.Items[j].PublishedAt
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return a.After(*b)
	})
	if len(result.Items) > 25 {
		result.Items = result.Items[:25]
	}
	newsMu.Lock()
	newsCache[key] = newsCached{time.Now(), result}
	newsMu.Unlock()
	return result
}

type rssEntry struct {
	Title   string `xml:"title"`
	Link    string `xml:"link"`
	PubDate string `xml:"pubDate"`
	Date    string `xml:"date"`
}
type atomEntry struct {
	Title string `xml:"title"`
	Links []struct {
		Href string `xml:"href,attr"`
		Rel  string `xml:"rel,attr"`
	} `xml:"link"`
	Published string `xml:"published"`
	Updated   string `xml:"updated"`
}

func fetchNews(raw, source string) ([]newsItem, error) {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Dragonfly/1.0 RSS reader")
	resp, err := newsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var doc struct {
		XMLName xml.Name
		Channel struct {
			Items []rssEntry `xml:"item"`
		} `xml:"channel"`
		Items   []rssEntry  `xml:"item"`
		Entries []atomEntry `xml:"entry"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	out := []newsItem{}
	switch doc.XMLName.Local {
	case "rss", "RDF":
		for _, entry := range append(doc.Channel.Items, doc.Items...) {
			date := entry.PubDate
			if date == "" {
				date = entry.Date
			}
			if u := safeURL(entry.Link); u != "" {
				out = append(out, newsItem{entry.Title, u, source, parseNewsDate(date)})
			}
		}
	case "feed":
		for _, entry := range doc.Entries {
			link := ""
			for _, l := range entry.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					link = l.Href
					break
				}
			}
			date := entry.Published
			if date == "" {
				date = entry.Updated
			}
			if u := safeURL(link); u != "" {
				out = append(out, newsItem{entry.Title, u, source, parseNewsDate(date)})
			}
		}
	default:
		return nil, fmt.Errorf("not an RSS/Atom feed")
	}
	return out, nil
}
func parseNewsDate(raw string) *time.Time {
	for _, format := range []string{time.RFC3339, time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, "Mon, 2 Jan 2006 15:04:05 -0700", "2006-01-02"} {
		if t, err := time.Parse(format, strings.TrimSpace(raw)); err == nil {
			return &t
		}
	}
	return nil
}
