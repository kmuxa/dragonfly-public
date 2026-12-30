package main

import (
	"sync"
	"time"
)

// lastGood answers from memory at once and refreshes behind the answer, so a
// slow source never holds up a page (Glance gives a widget five seconds).
// Callers share one refresh, and nothing is refreshed unless someone asks: it
// makes no more requests than waiting for each one would.
type lastGood[T any] struct {
	mu    sync.Mutex
	value T
	at    time.Time     // when value arrived; zero: nothing yet
	run   chan struct{} // closed when the running refresh ends
}

// get returns the last value and when it arrived. Older than ttl, it also
// starts a refresh, and waits for it at most first when there is no value yet,
// at most after otherwise. refreshing: a newer value is on its way.
func (c *lastGood[T]) get(ttl, first, after time.Duration, load func() T) (value T, at time.Time, refreshing bool) {
	c.mu.Lock()
	stale := c.at.IsZero() || time.Since(c.at) >= ttl
	if stale && c.run == nil {
		done := make(chan struct{})
		c.run = done
		go func() {
			fresh := load()
			c.mu.Lock()
			c.value, c.at, c.run = fresh, time.Now(), nil
			c.mu.Unlock()
			close(done)
		}()
	}
	run, wait := c.run, after
	if c.at.IsZero() {
		wait = first
	}
	c.mu.Unlock()
	if stale && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-run:
		case <-timer.C:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value, c.at, c.run != nil
}
