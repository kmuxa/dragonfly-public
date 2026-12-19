package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Native service control. Dragonfly's container can't reach the host's
// systemd, so a Start, Stop or Restart on a native Dev row becomes a request
// file in CONTROL_DIR. On the host, dragonfly-control.path sees it and runs
// deploy/server/control.py, which acts only on a unit that a service manifest
// names and writes the answer to CONTROL_RESULTS (next to the host facts, so
// the request folder empties). Off unless container control is on and
// CONTROL_DIR is set.
const nativeMarkTag = "service:" // stop marks of native services; never a container name

// nativeWait is how long a form waits for the host's answer.
var nativeWait = 20 * time.Second

type nativeRequest struct {
	ID     string    `json:"id"`
	Action string    `json:"action"`
	Nonce  string    `json:"nonce"`
	At     time.Time `json:"at"`
}

type nativeResult struct {
	ID      string    `json:"id"`
	Action  string    `json:"action"`
	OK      bool      `json:"ok"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

func controlDir() string { return strings.TrimSpace(os.Getenv("CONTROL_DIR")) }

func nativeOn() bool { return control != nil && controlDir() != "" }

// nativeUnit is the unit of the manifest with this id, when it runs natively:
// it names a unit and no container.
func nativeUnit(manifests []serviceManifest, id string) string {
	for _, m := range manifests {
		if m.ID == id && m.Unit != "" && m.Container == "" {
			return m.Unit
		}
	}
	return ""
}

func nativeResultsFile() string {
	if p := strings.TrimSpace(os.Getenv("CONTROL_RESULTS")); p != "" {
		return p
	}
	if f := os.Getenv("FACTS_FILE"); f != "" {
		return filepath.Join(filepath.Dir(f), "control.json")
	}
	return ""
}

func readNativeResults() map[string]nativeResult {
	out := map[string]nativeResult{}
	path := nativeResultsFile()
	if path == "" {
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var doc struct {
		Results map[string]nativeResult `json:"results"`
	}
	if json.Unmarshal(raw, &doc) == nil && doc.Results != nil {
		out = doc.Results
	}
	return out
}

// actNative asks the host to start, stop or restart a native service and
// waits for its answer.
func (c *containerControl) actNative(ctx context.Context, id, action string) (string, error) {
	dir := controlDir()
	if dir == "" {
		return "", errNotControllable
	}
	if !idRE.MatchString(id) || containerVerbs[action] == "" {
		return "", errInvalidAction
	}
	var manifests []serviceManifest
	if snap := currentServer(); snap != nil {
		manifests = snap.Manifests
	}
	if nativeUnit(manifests, id) == "" {
		return "", errNotControllable
	}
	nonceBytes := make([]byte, 12)
	if _, err := rand.Read(nonceBytes); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(nonceBytes)
	mark := nativeMarkTag + id
	if action == "stop" {
		// Mark first, so the check is gone before Gatus can see it fail.
		if err := c.state.mark(mark, []string{id}, time.Now()); err != nil {
			return "", fmt.Errorf("saving the stop mark failed: %v", err)
		}
		c.changed()
	}
	undo := func() {
		if action == "stop" {
			c.state.clear(mark)
			c.changed()
		}
	}
	body, _ := json.Marshal(nativeRequest{ID: id, Action: action, Nonce: nonce, At: time.Now().UTC()})
	// Written under a dot name, then renamed: the host ignores dot files.
	tmp, final := filepath.Join(dir, "."+nonce+".tmp"), filepath.Join(dir, nonce+".json")
	if err := os.WriteFile(tmp, body, 0o640); err != nil {
		undo()
		return "", fmt.Errorf("can't reach the host helper: %v", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		undo()
		return "", fmt.Errorf("can't reach the host helper: %v", err)
	}
	deadline := time.NewTimer(nativeWait)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if r, ok := readNativeResults()[nonce]; ok {
			if !r.OK {
				undo()
				return "", errors.New(orDefault(r.Message, "the host couldn't "+action+" "+id))
			}
			if action != "stop" {
				if err := c.state.clear(mark); err != nil {
					log.Printf("service control: %v", err)
				}
				c.changed()
				return id + " " + containerVerbs[action], nil
			}
			return id + " stopped · its checks pause until you start it", nil
		}
		select {
		case <-deadline.C:
			// Nobody picked it up: take it back, so it can't run later by surprise.
			if os.Remove(final) == nil {
				undo()
				return "", fmt.Errorf("no answer from the host: is dragonfly-control.path running? (systemctl --user status dragonfly-control.path)")
			}
			return "", fmt.Errorf("the host is still working on it: %s %s", action, id)
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
	}
}

// reconcileNative clears the stop mark of a native service that is running
// again, however it was started, so its checks and alerts come back.
func reconcileNative(facts *hostFacts) {
	if control == nil || facts == nil {
		return
	}
	for name, m := range control.state.read() {
		id, ok := strings.CutPrefix(name, nativeMarkTag)
		if !ok || time.Since(m.At) <= markGrace || facts.GeneratedAt.Before(m.At) {
			continue
		}
		if f, ok := facts.Services[id]; ok && f.Unit == "active" {
			if err := control.state.clear(name); err != nil {
				log.Printf("service control: %v", err)
				continue
			}
			log.Printf("service control: %s is running again; its checks resume", id)
		}
	}
}
