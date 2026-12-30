package main

import (
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStatsSourceStaysOnThisServer(t *testing.T) {
	item := []statsItem{{Label: "served", Metric: "requests_total"}}
	for url, ok := range map[string]bool{
		"http://imgproxy:8081/metrics": true, "http://10.0.0.4:9000/m": true, "http://172.18.0.2/m": true,
		"https://example.com/metrics": false, "http://8.8.8.8/m": false, "http://127.0.0.1:7801/dev": false, "http://localhost/m": false, "file:///etc/passwd": false, "": false,
	} {
		if err := (&statsSource{Type: "prometheus", URL: url, Items: item}).check(); (err == nil) != ok {
			t.Errorf("%q: %v", url, err)
		}
	}
	for _, bad := range []statsSource{
		{Type: "xml", URL: "http://a/", Items: item},
		{Type: "prometheus", URL: "http://a/"},
		{Type: "json", URL: "http://a/", Items: item},
		{Type: "prometheus", URL: "http://a/", Items: []statsItem{{Metric: "x"}}},
	} {
		if bad.check() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestStatsFigures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json" {
			w.Write([]byte(`{"queue": {"size": 12900}, "state": "idle"}`))
			return
		}
		w.Write([]byte("# HELP requests_total x\nrequests_total{code=\"200\"} 1200\nrequests_total{code=\"404\"} 84\nrequests_total_other 5\nerrors_total 3\nvips_memory_bytes 5242880 1700000000\nbroken NaN\n"))
	}))
	defer server.Close()
	s := newServiceStats()
	got, err := s.source(t.Context(), statsSource{Type: "prometheus", URL: server.URL, Items: []statsItem{
		{Label: "served", Metric: "requests_total"}, {Label: "errors", Metric: "errors_total", Bad: true}, {Label: "memory", Metric: "vips_memory_bytes", Unit: "bytes"}, {Label: "gone", Metric: "nope"}, {Label: "failures", Metric: "none_yet", Bad: true},
	}})
	want := []figure{{Value: "1,284", Label: "served"}, {Value: "3", Label: "errors", Tone: "bad"}, {Value: "5.0", Unit: "MiB", Label: "memory"}, {Value: "—", Label: "gone"}, {Value: "0", Label: "failures", Tone: "ok"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("prometheus: %v %+v", err, got)
	}
	got, err = s.source(t.Context(), statsSource{Type: "json", URL: server.URL + "/json", Items: []statsItem{{Label: "queued", Path: "queue.size"}, {Label: "state", Path: "state"}}})
	if err != nil || !reflect.DeepEqual(got, []figure{{Value: "12.9K", Label: "queued"}, {Value: "idle", Label: "state"}}) {
		t.Fatalf("json: %v %+v", err, got)
	}
}

func proto(field int, value []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(field<<3|2))
	return append(binary.AppendUvarint(out, uint64(len(value))), value...)
}

func diunImage(name, tag, digest string) []byte {
	latest := append(proto(1, []byte(tag)), proto(2, []byte("application/x"))...)
	latest = append(latest, proto(3, []byte(digest))...)
	latest = append(latest, 7<<3, 200, 1) // size, a number to skip
	body := append(proto(1, []byte(name)), 2<<3, 1)
	return proto(1, append(body, proto(3, latest)...))
}

func TestDiunUpdates(t *testing.T) {
	answer := append(diunImage("docker.io/library/postgres", "17", "sha256:new"), diunImage("ghcr.io/imgproxy/imgproxy", "v4", "sha256:same")...)
	answer = append(answer, diunImage("cgr.dev/chainguard/minio", "", "sha256:newer")...)
	var paths []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Proto+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.Write(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(answer))))
		w.Write(answer)
		w.Header().Set("Grpc-Status", "0")
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	got, err := diunImages(t.Context(), server.URL)
	if err != nil || len(got) != 3 || got["docker.io/library/postgres:17"] != "sha256:new" || got["cgr.dev/chainguard/minio"] != "sha256:newer" {
		t.Fatalf("list: %v %v", err, got)
	}
	if len(paths) != 1 || paths[0] != "HTTP/2.0 /pb.ImageService/ImageList" {
		t.Fatalf("asked %v", paths)
	}

	f, docker := newFakeDocker(t)
	f.images = []map[string]any{
		{"Id": "sha256:db", "RepoDigests": []string{"postgres@sha256:old"}},
		{"Id": "sha256:img", "RepoDigests": []string{"ghcr.io/imgproxy/imgproxy@sha256:same"}},
		{"Id": "sha256:own"},
	}
	ctl, _ := newTestControl(t, docker.URL)
	running := func(name, image, id string) discoveredContainer {
		return discoveredContainer{dockerContainer: dockerContainer{ID: name, Names: []string{"/" + name}, Image: image, ImageID: id, State: "running"}}
	}
	snap := &serverSnapshot{Containers: map[string]discoveredContainer{
		"db": running("db", "postgres:17", "sha256:db"), "db2": running("db2", "postgres:17", "sha256:db"),
		"img": running("img", "ghcr.io/imgproxy/imgproxy:v4", "sha256:img"), "own": running("own", "own:local", "sha256:own"),
		"store": running("store", "cgr.dev/chainguard/minio@sha256:pinned", "sha256:gone"),
	}}
	t.Setenv("DIUN_API", server.URL)
	s := newServiceStats()
	s.diun(t.Context(), serverService{ID: "diun", Container: "diun"}, snap, ctl)
	if !s.outdated("db") || !s.outdated("db2") || !s.outdated("store") || s.outdated("img") || s.outdated("own") {
		t.Fatalf("outdated: %v", s.updates)
	}
	if got := s.of("diun"); len(got) != 3 || got[0].Value != "2" || got[0].Tone != "warn" || got[1].Value != "3" || got[2].Value != "1" {
		t.Fatalf("figures: %+v", got)
	}
	if names := s.updatedImages(snap); strings.Join(names, ",") != "minio,postgres" {
		t.Fatalf("names: %v", names)
	}
}

func TestProtoFieldsRefusesNonsense(t *testing.T) {
	for _, b := range [][]byte{{0xff}, {1<<3 | 2, 200}, {1<<3 | 1, 1}, {1<<3 | 3}, {1 << 3}} {
		if protoFields(b, func(int, []byte) error { return nil }) == nil {
			t.Errorf("accepted %v", b)
		}
	}
}

// A refused key is never tried again, however often the figures are due.
func TestBeszelRefusalIsNeverRetried(t *testing.T) {
	quiet := guardNotify
	guardNotify = func(string) {}
	t.Cleanup(func() { guardNotify = quiet })
	var asked atomic.Int32
	refuse := atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if refuse.Load() || r.Header.Get("Authorization") != "key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"items": [{"name": "a", "status": "up", "info": {"cpu": 6.5, "dp": 25.2}}, {"name": "b", "status": "down", "info": {"cpu": 99, "dp": 99}}]}`))
	}))
	defer server.Close()
	t.Setenv("BESZEL_API_KEY", "key")
	t.Setenv("BESZEL_API_URL", "")
	snap := &serverSnapshot{Services: []serverService{{ID: "beszel", Container: "beszel", State: "running", Image: "henrygd/beszel:0.22", HealthURL: server.URL + "/api/health"}}}
	s := newServiceStats()
	s.refresh(t.Context(), snap, nil)
	if got := s.of("beszel"); len(got) != 3 || got[0] != (figure{Value: "1", Unit: "/2", Label: "systems up", Tone: "bad"}) || got[1].Value != "6" && got[1].Value != "7" || got[2].Value != "25" {
		t.Fatalf("figures: %+v", got)
	}
	refuse.Store(true)
	for i := 0; i < 20; i++ {
		s.refresh(t.Context(), snap, nil)
	}
	if n := asked.Load(); n != 2 {
		t.Fatalf("asked %d times: one good answer and one refusal are the end of it", n)
	}
	t.Setenv("BESZEL_API_KEY", "")
	s = newServiceStats()
	s.refresh(t.Context(), snap, nil)
	if asked.Load() != 2 {
		t.Fatal("no key, no request")
	}
	if s.set("x", []figure{{}}); s.of("x") == nil {
		t.Fatal("fresh figures are shown")
	}
	s.figures["x"] = statsFigures{figures: []figure{{}}, at: time.Now().Add(-statsMaxAge)}
	if s.of("x") != nil {
		t.Fatal("old figures are not")
	}
}

func TestCompact(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 7: "7", 2.25: "2.2", 999: "999", 1284: "1,284", 9999: "9,999", 12900: "12.9K", 4.2e6: "4.2M", 3e9: "3B"} {
		if got := compact(v); got != want {
			t.Errorf("%v: %q, want %q", v, got, want)
		}
	}
}
