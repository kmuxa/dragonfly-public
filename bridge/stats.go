package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Figures of particular services: Beszel's systems, Diun's image updates, and
// whatever a manifest's `stats` names. All of it is read from apps on this
// server, in the background, so the page never waits for them. A refusal
// follows the same rule as anything outside (guard.go).
const (
	statsEvery  = time.Minute
	diunEvery   = 5 * time.Minute
	statsMaxAge = 10 * time.Minute
)

// statsSource is a manifest's `stats`: up to three figures from a Prometheus
// page or a JSON answer.
type statsSource struct {
	Type  string      `json:"type"` // "prometheus" or "json"
	URL   string      `json:"url"`
	Items []statsItem `json:"items"`
}
type statsItem struct {
	Label  string `json:"label"`
	Metric string `json:"metric"` // prometheus: the metric's name; its series are added up
	Path   string `json:"path"`   // json: keys separated by dots
	Unit   string `json:"unit"`   // "bytes" is made readable; anything else is shown as it is
	Bad    bool   `json:"bad"`    // anything above zero is a problem
}

func (s *statsSource) check() error {
	if s.Type != "prometheus" && s.Type != "json" {
		return errors.New("type must be prometheus or json")
	}
	u, err := url.Parse(s.URL)
	if err != nil || safeURL(s.URL) == "" {
		return errors.New("url must be http(s)")
	}
	// Asked every minute, so only ever something on this server's own networks.
	ip := net.ParseIP(u.Hostname())
	if !(ip != nil && ip.IsPrivate()) && (ip != nil || strings.Contains(u.Hostname(), ".") || strings.EqualFold(u.Hostname(), "localhost")) {
		return errors.New("url must be a container's name or a private address")
	}
	if len(s.Items) == 0 || len(s.Items) > 3 {
		return errors.New("give one to three items")
	}
	for _, i := range s.Items {
		if i.Label == "" || (s.Type == "prometheus") != (i.Metric != "") || (s.Type == "json") != (i.Path != "") {
			return errors.New("each item needs a label, and a metric (prometheus) or a path (json)")
		}
	}
	return nil
}

type statsFigures struct {
	figures []figure
	at      time.Time
}

type serviceStats struct {
	client, beszel *http.Client
	mu             sync.Mutex
	figures        map[string]statsFigures // by service id
	diunAt         time.Time
	updates        map[string]bool // container name → its image has a newer version
	updatesAt      time.Time
}

func newServiceStats() *serviceStats {
	return &serviceStats{
		client:  &http.Client{Timeout: 5 * time.Second, Transport: newGuard(nil, false)},
		beszel:  &http.Client{Timeout: 5 * time.Second, Transport: newGuard(nil, true)},
		figures: map[string]statsFigures{}, updates: map[string]bool{},
	}
}

var svcStats = newServiceStats()

func (s *serviceStats) of(id string) []figure {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.figures[id]; ok && time.Since(f.at) < statsMaxAge {
		return f.figures
	}
	return nil
}

// outdated reports whether Diun knows a newer image for this container.
func (s *serviceStats) outdated(container string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return container != "" && time.Since(s.updatesAt) < 3*diunEvery && s.updates[container]
}

func (s *serviceStats) set(id string, figures []figure) {
	s.mu.Lock()
	s.figures[id] = statsFigures{figures: figures, at: time.Now()}
	s.mu.Unlock()
}

func (s *serviceStats) run(ctl *containerControl) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), statsEvery)
		s.refresh(ctx, currentServer(), ctl)
		cancel()
		time.Sleep(statsEvery)
	}
}

func (s *serviceStats) refresh(ctx context.Context, snap *serverSnapshot, ctl *containerControl) {
	if snap == nil {
		return
	}
	for _, m := range snap.Manifests {
		if m.Stats != nil {
			if figures, err := s.source(ctx, *m.Stats); err == nil {
				s.set(m.ID, figures)
			}
		}
	}
	for _, svc := range snap.Services {
		if svc.Container == "" || !isRunning(svc.State) {
			continue
		}
		switch imageRepo(svc.Image) {
		case "henrygd/beszel":
			if key := strings.TrimSpace(os.Getenv("BESZEL_API_KEY")); key != "" {
				base := strings.TrimRight(safeURL(os.Getenv("BESZEL_API_URL")), "/")
				if u, err := url.Parse(svc.HealthURL); base == "" && err == nil && u.Host != "" {
					base = u.Scheme + "://" + u.Host
				}
				if base != "" {
					if figures, err := s.beszelFigures(ctx, base, key); err == nil {
						s.set(svc.ID, figures)
					}
				}
			}
		case "crazymax/diun":
			s.mu.Lock()
			due := time.Since(s.diunAt) >= diunEvery
			if due {
				s.diunAt = time.Now()
			}
			s.mu.Unlock()
			if due && ctl != nil {
				s.diun(ctx, svc, snap, ctl)
			}
		}
	}
}

func (s *serviceStats) get(ctx context.Context, client *http.Client, raw, key string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func (s *serviceStats) source(ctx context.Context, src statsSource) ([]figure, error) {
	body, err := s.get(ctx, s.client, src.URL, "")
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if src.Type == "json" {
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, err
		}
	}
	var out []figure
	for _, item := range src.Items {
		f := figure{Value: "—", Label: item.Label}
		value, text, ok := 0.0, "", false
		if src.Type == "prometheus" {
			value, ok = prometheusSum(body, item.Metric)
			ok = ok || item.Bad // a counter of problems appears with the first one
		} else if raw, found := jsonPath(doc, item.Path); found {
			if value, ok = raw.(float64); !ok {
				text, _ = raw.(string)
			}
		}
		switch {
		case ok && item.Unit == "bytes":
			f = byteFigure(uint64(max(value, 0)), item.Label)
		case ok:
			f.Value, f.Unit = compact(value), item.Unit
		case text != "":
			f.Value = truncate(text, 12)
		}
		if ok && item.Bad {
			f.Tone = "ok"
			if value > 0 {
				f.Tone = "bad"
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// prometheusSum adds up every series of one metric.
func prometheusSum(body []byte, metric string) (float64, bool) {
	sum, found := 0.0, false
	lines := bufio.NewScanner(bytes.NewReader(body))
	lines.Buffer(make([]byte, 64<<10), 1<<20)
	for lines.Scan() {
		rest, ok := strings.CutPrefix(lines.Text(), metric)
		if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '{') {
			continue
		}
		if i := strings.LastIndexByte(rest, '}'); i >= 0 {
			rest = rest[i+1:]
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			if n, err := strconv.ParseFloat(fields[0], 64); err == nil && n == n {
				sum, found = sum+n, true
			}
		}
	}
	return sum, found
}

// compact writes 1284 as 1,284 and 12900 as 12.9K.
func compact(v float64) string {
	for _, step := range []struct {
		from, by float64
		suffix   string
	}{{1e9, 1e9, "B"}, {1e6, 1e6, "M"}, {1e4, 1e3, "K"}} {
		if v >= step.from {
			return strings.TrimSuffix(strconv.FormatFloat(v/step.by, 'f', 1, 64), ".0") + step.suffix
		}
	}
	if v != float64(int64(v)) {
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	if v >= 1000 {
		return fmt.Sprintf("%d,%03d", int64(v)/1000, int64(v)%1000)
	}
	return strconv.FormatInt(int64(v), 10)
}

// ── Beszel ──────────────────────────────────────────────────────

// beszelFigures needs an API key of a read-only Beszel user (Beszel 0.22 or
// newer, Settings › API keys).
func (s *serviceStats) beszelFigures(ctx context.Context, base, key string) ([]figure, error) {
	body, err := s.get(ctx, s.beszel, base+"/api/collections/systems/records?perPage=200&fields=name,status,info", key)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Items []struct {
			Status string `json:"status"`
			Info   struct {
				CPU  float64 `json:"cpu"`
				Disk float64 `json:"dp"`
			} `json:"info"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	up, cpu, disk := 0, 0.0, 0.0
	for _, i := range doc.Items {
		if i.Status == "up" {
			up++
			cpu, disk = max(cpu, i.Info.CPU), max(disk, i.Info.Disk)
		}
	}
	systems := figure{Value: fmt.Sprint(up), Unit: fmt.Sprintf("/%d", len(doc.Items)), Label: "systems up", Tone: "ok"}
	if up < len(doc.Items) {
		systems.Tone = "bad"
	}
	full := figure{Value: fmt.Sprintf("%.0f", disk), Unit: "%", Label: "fullest disk"}
	if disk >= 85 {
		full.Tone = "warn"
	}
	return []figure{systems, {Value: fmt.Sprintf("%.0f", cpu), Unit: "%", Label: "highest CPU"}, full}, nil
}

// ── Diun ────────────────────────────────────────────────────────

type dockerImage struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
}

func (d *dockerClient) images(ctx context.Context) ([]dockerImage, error) {
	var out []dockerImage
	_, err := d.call(ctx, http.MethodGet, "/images/json", nil, 8<<20, &out)
	return out, err
}

// diunKey writes an image the way Diun does: "redis:8" is
// "docker.io/library/redis:8", and a reference with only a digest has no tag.
func diunKey(image string) string {
	name, digest, pinned := strings.Cut(image, "@")
	first, _, slash := strings.Cut(name, "/")
	switch {
	case !slash:
		name = "docker.io/library/" + name
	case !strings.ContainsAny(first, ".:") && first != "localhost":
		name = "docker.io/" + name
	}
	if strings.LastIndex(name, ":") <= strings.LastIndex(name, "/") && !(pinned && digest != "") {
		name += ":latest"
	}
	return name
}

// diun compares the newest images Diun has seen with the ones the containers
// run. Diun does the asking at the registries, on its own schedule; this only
// reads its list over the Docker network.
func (s *serviceStats) diun(ctx context.Context, svc serverService, snap *serverSnapshot, ctl *containerControl) {
	addr := envOr("DIUN_API", "http://"+svc.Container+":42286")
	latest, err := diunImages(ctx, addr)
	if err != nil {
		return
	}
	images, err := ctl.docker.images(ctx)
	if err != nil {
		return
	}
	digests := map[string][]string{}
	for _, i := range images {
		for _, d := range i.RepoDigests {
			_, digest, _ := strings.Cut(d, "@")
			digests[i.ID] = append(digests[i.ID], digest)
		}
	}
	outdated, updates := map[string]bool{}, map[string]bool{}
	for name, c := range snap.Containers {
		key := diunKey(c.Image)
		newest, ok := latest[key]
		have := digests[c.ImageID]
		if _, pinned, isPinned := strings.Cut(c.Image, "@"); isPinned {
			have = append(have, pinned)
		}
		if ok && isRunning(c.State) && len(have) > 0 && !contains(have, newest) {
			outdated[name], updates[key] = true, true
		}
	}
	s.mu.Lock()
	s.updates, s.updatesAt = outdated, time.Now()
	s.mu.Unlock()
	f := figure{Value: fmt.Sprint(len(updates)), Label: "updates", Tone: "ok"}
	if len(updates) > 0 {
		f.Tone = "warn"
	}
	s.set(svc.ID, []figure{f, {Value: fmt.Sprint(len(latest)), Label: "images watched"}, {Value: fmt.Sprint(max(0, len(latest)-len(updates))), Label: "up to date"}})
}

// updatedImages names what has a newer version, for Diun's card.
func (s *serviceStats) updatedImages(snap *serverSnapshot) []string {
	names := map[string]bool{}
	if snap != nil {
		for name, c := range snap.Containers {
			if s.outdated(name) {
				names[imageName(c.Image)] = true
			}
		}
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// diunImages calls ImageService.ImageList of Diun's gRPC API: HTTP/2 without
// TLS and one empty message. Its answer is small enough to read by hand.
func diunImages(ctx context.Context, base string) (map[string]string, error) {
	transport := &http.Transport{Protocols: new(http.Protocols)}
	transport.Protocols.SetUnencryptedHTTP2(true)
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/pb.ImageService/ImageList", bytes.NewReader(make([]byte, 5)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	status := orDefault(resp.Trailer.Get("Grpc-Status"), resp.Header.Get("Grpc-Status"))
	if resp.StatusCode != http.StatusOK || (status != "" && status != "0") {
		return nil, fmt.Errorf("diun answered HTTP %d, gRPC status %q", resp.StatusCode, status)
	}
	if len(body) < 5 || body[0] != 0 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
		return nil, errors.New("diun's answer isn't one plain message")
	}
	out := map[string]string{}
	err = protoFields(body[5:], func(field int, image []byte) error {
		if field != 1 { // ImageListResponse.images
			return nil
		}
		var name, tag, digest string
		if err := protoFields(image, func(field int, value []byte) error {
			switch field {
			case 1: // name
				name = string(value)
			case 3: // latest manifest: tag = 1, digest = 3
				return protoFields(value, func(field int, value []byte) error {
					if field == 1 {
						tag = string(value)
					} else if field == 3 {
						digest = string(value)
					}
					return nil
				})
			}
			return nil
		}); err != nil {
			return err
		}
		if tag != "" {
			name += ":" + tag
		}
		out[name] = digest
		return nil
	})
	return out, err
}

// protoFields calls each for every length-delimited field of a protobuf
// message and skips the others.
func protoFields(b []byte, each func(field int, value []byte) error) error {
	bad := errors.New("not a protobuf message")
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return bad
		}
		b = b[n:]
		switch key & 7 {
		case 0:
			if _, n = binary.Uvarint(b); n <= 0 {
				return bad
			}
		case 1:
			n = 8
		case 5:
			n = 4
		case 2:
			size, m := binary.Uvarint(b)
			if m <= 0 || size > uint64(len(b)-m) {
				return bad
			}
			if err := each(int(key>>3), b[m:m+int(size)]); err != nil {
				return err
			}
			n = m + int(size)
		default:
			return bad
		}
		if n > len(b) {
			return bad
		}
		b = b[n:]
	}
	return nil
}
