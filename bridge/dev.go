package main

import (
	"net/http"
	"net/url"
)

// rowControl is what a Dev row can do: a container's Docker state, meters and
// buttons, or a native service's systemd state and buttons. Action is the
// form path; the template adds /start, /stop or /restart.
type rowControl struct {
	containerRow
	Kind   string `json:"kind"` // "container" or "service"
	Action string `json:"action"`
}

type devResponse struct {
	Environment  deploymentEnvironment `json:"environment"`
	Control      bool                  `json:"control"` // container control is on
	ControlError string                `json:"controlError,omitempty"`
	Disk         *diskUsage            `json:"disk,omitempty"`
	Flash        *containerFlash       `json:"flash,omitempty"`
	MetricsURL   string                `json:"metricsUrl,omitempty"`
	Files        *filesView            `json:"files,omitempty"` // Dragonfly Files, when it's on
}

// handleDev serves the Dev tab: every service on the server, A to Z within
// each group, each with its controls when it has any.
func handleDev(w http.ResponseWriter, r *http.Request) {
	var gatus []gatusStatus
	_ = fetchJSON(envOr("GATUS_API_URL", "http://127.0.0.1:8082/api/v1/endpoints/statuses"), "", &gatus)
	snap := currentServer()
	resp := devResponse{Environment: loadOthers(gatus, snap), Files: loadFilesView()}
	if control == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.Control = true
	containers, err := control.snapshot(r.Context())
	if err != nil {
		resp.ControlError = err.Error()
	} else {
		resp.Disk, resp.Flash, resp.MetricsURL = &containers.Disk, containers.Flash, containers.MetricsURL
	}
	attachControls(&resp.Environment, containers.Containers, snap, control.state.read())
	writeJSON(w, http.StatusOK, resp)
}

// attachControls joins rows to their containers by name, and to their
// systemd units when native control is on.
func attachControls(env *deploymentEnvironment, containers []containerRow, snap *serverSnapshot, marks map[string]stoppedMark) {
	byName := make(map[string]containerRow, len(containers))
	for _, c := range containers {
		byName[c.Name] = c
	}
	native := nativeOn()
	for i := range env.Services {
		s := &env.Services[i]
		if c, ok := byName[s.container]; ok && s.container != "" {
			s.Control = &rowControl{containerRow: c, Kind: "container", Action: "/api/containers/" + url.PathEscape(c.Name)}
			continue
		}
		if !native || s.container != "" || s.unit == "" || snap == nil || nativeUnit(snap.Manifests, s.serviceID) == "" {
			continue
		}
		row := containerRow{Name: s.serviceID, State: "unknown", Status: s.unit}
		if snap.Facts != nil {
			if f, ok := snap.Facts.Services[s.serviceID]; ok && f.Unit != "" {
				row.State = f.Unit
			}
		}
		row.Running = row.State == "active"
		_, row.StoppedByYou = marks[nativeMarkTag+s.serviceID]
		row.StoppedByYou = row.StoppedByYou && !row.Running
		s.Control = &rowControl{containerRow: row, Kind: "service", Action: "/api/services/" + url.PathEscape(s.serviceID)}
	}
}
