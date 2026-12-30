package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// An hour of CPU and memory for the charts, one sample a minute, kept by
// Dragonfly itself so the charts need no other app. Containers are keyed by
// name and native services by "service:id", so a series survives an update of
// the container. Everything measured here is on this server.
const (
	historyKeep = 60
	historyGap  = 15 * time.Minute // a longer silence starts the chart again
	historySave = 5                // samples between writes to disk
	hostKey     = "host"
)

type series struct {
	CPU  []float64 `json:"cpu"`
	Mem  []float64 `json:"mem"`
	Temp []float64 `json:"temp,omitempty"`
	At   time.Time `json:"at"`
}

type historyStore struct {
	path string
	mu   sync.Mutex
	all  map[string]*series
}

var history = newHistory("")

func newHistory(path string) *historyStore {
	h := &historyStore{path: path, all: map[string]*series{}}
	if path == "" {
		return h
	}
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, &h.all) != nil || h.all == nil {
			h.all = map[string]*series{}
		}
		for key, s := range h.all {
			if s == nil {
				delete(h.all, key)
			}
		}
	}
	return h
}

func keep(list []float64, v float64) []float64 {
	list = append(list, v)
	if len(list) > historyKeep {
		list = append([]float64(nil), list[len(list)-historyKeep:]...)
	}
	return list
}

func (h *historyStore) add(key string, cpu, mem, temp float64, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.all[key]
	if s == nil || at.Sub(s.At) > historyGap || at.Before(s.At) {
		s = &series{}
		h.all[key] = s
	}
	s.CPU, s.Mem, s.At = keep(s.CPU, round2(cpu)), keep(s.Mem, mem), at
	if temp > 0 {
		s.Temp = keep(s.Temp, round2(temp))
	}
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

// get returns a copy; empty when nothing recent is known.
func (h *historyStore) get(key string) series {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.all[key]
	if s == nil || time.Since(s.At) > historyGap {
		return series{}
	}
	return series{CPU: append([]float64(nil), s.CPU...), Mem: append([]float64(nil), s.Mem...), Temp: append([]float64(nil), s.Temp...), At: s.At}
}

func (h *historyStore) save() {
	if h.path == "" {
		return
	}
	h.mu.Lock()
	for key, s := range h.all {
		if time.Since(s.At) > historyGap {
			delete(h.all, key)
		}
	}
	body, err := json.Marshal(h.all)
	h.mu.Unlock()
	if err == nil {
		err = writeState(h.path, body)
	}
	if err != nil {
		log.Printf("history: %v", err)
	}
}

// writeState replaces a file in the state folder in one step.
func writeState(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// record takes one sample of the machine, every running container and every
// native service.
func record(ctx context.Context, h *historyStore, ctl *containerControl) {
	now := time.Now()
	if r := host.read(); r.HasCPU {
		h.add(hostKey, r.CPU, float64(r.MemUsed), r.Temp, now)
	}
	if snap := currentServer(); snap != nil && snap.Facts != nil {
		for id, f := range snap.Facts.Services {
			key := nativeMarkTag + id
			if f.Memory > 0 && snap.Facts.GeneratedAt.After(h.get(key).At) && time.Since(snap.Facts.GeneratedAt) < factsMaxAge {
				h.add(key, f.CPUPercent, float64(f.Memory), 0, snap.Facts.GeneratedAt)
			}
		}
	}
	if ctl != nil {
		for name, s := range ctl.measureAll(ctx) {
			h.add(name, s.cpu, float64(s.memUsed), 0, s.at)
		}
	}
}

func (h *historyStore) run(ctl *containerControl, every time.Duration) {
	time.Sleep(10 * time.Second) // CPU use needs some time to compare with
	for n := 1; ; n++ {
		ctx, cancel := context.WithTimeout(context.Background(), every)
		record(ctx, h, ctl)
		cancel()
		if n%historySave == 0 {
			h.save()
		}
		time.Sleep(every)
	}
}

// measureAll refreshes every running container and returns the samples by name.
func (c *containerControl) measureAll(ctx context.Context) map[string]statsSample {
	listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	list, err := c.docker.list(listCtx)
	if err != nil {
		return nil
	}
	ids, names := []string{}, map[string]string{}
	for _, ct := range list {
		if isRunning(ct.State) {
			ids = append(ids, ct.ID)
			names[ct.ID] = ct.name()
		}
	}
	select {
	case <-c.refreshStats(ids):
	case <-ctx.Done():
		return nil
	}
	out := map[string]statsSample{}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, name := range names {
		if s, ok := c.samples[id]; ok && s.err == "" {
			out[name] = s
		}
	}
	return out
}
