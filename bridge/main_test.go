package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEvents(t *testing.T) {
	ics := httptest.NewServer(http.FileServer(http.Dir("testdata")))
	defer ics.Close()

	accra, _ := time.LoadLocation("Africa/Accra")
	time.Local = accra
	now = func() time.Time { return time.Date(2026, 10, 3, 12, 0, 0, 0, accra) }
	t.Setenv("ICS_TEST", ics.URL+"/sample.ics")

	got := get(t, "/events/test?days=30&limit=10")

	// Weekly standup ×4 (RRULE expanded) + one all-day deadline; the 2025 event is filtered out.
	want := []struct {
		title  string
		start  string
		allDay bool
	}{
		{"Weekly standup", "2026-10-05T09:00:00Z", false},
		{"GRA filing deadline", "2026-10-10T00:00:00Z", true},
		{"Weekly standup", "2026-10-12T09:00:00Z", false},
		{"Weekly standup", "2026-10-19T09:00:00Z", false},
		{"Weekly standup", "2026-10-26T09:00:00Z", false},
	}
	if len(got.Events) != len(want) {
		t.Fatalf("got %d events, want %d: %+v", len(got.Events), len(want), got.Events)
	}
	for i, w := range want {
		e := got.Events[i]
		if e.Title != w.title || e.Start.Format(time.RFC3339) != w.start || e.AllDay != w.allDay {
			t.Errorf("event %d = %q %s allDay=%v, want %q %s allDay=%v",
				i, e.Title, e.Start.Format(time.RFC3339), e.AllDay, w.title, w.start, w.allDay)
		}
	}

	if got := get(t, "/events/test?days=30&limit=2"); len(got.Events) != 2 {
		t.Errorf("limit=2 returned %d events", len(got.Events))
	}

	// An all-day event stays listed until its day is over.
	now = func() time.Time { return time.Date(2026, 10, 10, 18, 0, 0, 0, accra) }
	if got := get(t, "/events/test?limit=1"); len(got.Events) != 1 || got.Events[0].Title != "GRA filing deadline" {
		t.Errorf("on the day, want the all-day deadline first, got %+v", got.Events)
	}
}

func TestUnconfiguredFeedReturnsNotice(t *testing.T) {
	got := get(t, "/events/nothing")
	if got.Notice == "" || len(got.Events) != 0 {
		t.Errorf("want empty events with a notice, got %+v", got)
	}
}

type response struct {
	Events []event `json:"events"`
	Notice string  `json:"notice"`
}

func get(t *testing.T, path string) response {
	t.Helper()
	rec := httptest.NewRecorder()
	handleEvents(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body)
	}
	var r response
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}
