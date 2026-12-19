Implement one-pane home lab container control in Dragonfly (this repo). Read AGENTS.md first and follow it (Colima on macOS, Go 1.27 tests in a container, efficient resource use). Work on a new branch off `dev`; commit in small, imperative-subject commits; don't push or open a PR until I ask.

## Background and decisions already made (don't re-litigate)
- The home lab server runs Beszel (metrics history), Dozzle (logs), Gatus (inside Dragonfly), Diun (image updates) and Dragonfly/Glance (the single pane). We decided NOT to add Portainer: it would be a second source of truth beside the compose files `install.sh` manages, and it overlaps Dozzle and Beszel.
- Glance becomes the one place to see services, open them, and stop/start/restart them to reclaim resources. Pause is out of scope: it frees CPU but not RAM. Stopping frees RAM; neither frees disk, hence a separate "Reclaim disk" action.
- Security: Dragonfly must NEVER mount the raw Docker socket. It talks only to a socket proxy (wollomatic/socket-proxy) that allows only GET container list/stats/inspect, POST start/stop/restart, and image/build-cache prune. No create, exec or delete. Only containers labelled `dragonfly.control=true` may be controlled; the bridge re-checks the label server-side on every action.
- The same image also runs on Render, Koyeb and Modal. The feature must be entirely off (no widget content, routes return 404) when `DOCKER_PROXY_URL` is unset.

## Architecture to respect
- `entrypoint.sh`: oauth2-proxy (Google) → gateway on 127.0.0.1:7802 (`bridge/gateway.go`) → Glance on :8080, Gatus at /gatus. Private bridge APIs live on 127.0.0.1:7801 (`bridge/main.go`).
- `GET /api/home/snapshots` in `gateway.go` shows how a browser-facing route re-validates the Glance password session (the second lock after Google). Mutating routes must do the same.
- `bridge/homelab.go` generates the Gatus `homelab.yml` from `HOMELAB_INVENTORY` and rewrites it on change; Telegram alerts come from those checks.
- `deploy/homelab/compose.yml`, `deploy/homelab/README.md` and `install.sh` run the home lab copy. Also see `docs/plans/homelab-monitoring.md` for prior context.

## Tasks
1. `bridge/containers.go`: a client for `DOCKER_PROXY_URL` (timeouts, small response limits). List labelled containers with name, state, CPU %, RAM used, memory limit, `dragonfly.url` link and the image, sorted by RAM descending.
2. Private bridge route `GET /containers` on :7801 for Glance's `custom-api` widget.
3. Gateway routes:
   - `POST /api/containers/{name}/{start|stop|restart}`
   - `POST /api/disk/prune` (build cache plus dangling images; report bytes reclaimed)

   Each must: validate the Glance session as snapshots does, reject a missing or foreign `Origin`, validate the name and action, re-check the label, then 303-redirect back to the referring dashboard page. Add a short success/failure flash via query string if simple.
4. Keep a small state file (under a writable dir, e.g. /tmp or a configurable path) of containers stopped from the dashboard. Show them as "stopped by you", and leave them out of the generated Gatus `homelab.yml` until started again, so Telegram stays quiet. Starting from the dashboard clears the mark.
5. Glance widget: a "Top consumers" `custom-api` widget using plain `<form method="post">` buttons (no JavaScript). Each row has the name linking to `dragonfly.url`, RAM/CPU bars, a state pill, Stop/Start/Restart buttons, and small Beszel/Dozzle links (URLs from env vars such as `BESZEL_URL`/`DOZZLE_URL`, which are optional). Also add a "Reclaim disk" button with `docker system df` totals. Place it on the Muxaase › Others tab, or a new page following the AGENTS.md page conventions, whichever fits the existing layout better; explain your choice. Use `df-` CSS classes and support light/dark and mobile.
6. `deploy/homelab/compose.yml`: join the socket proxy's network and set `DOCKER_PROXY_URL`. Document new variables in `.env.example`. Update `deploy/homelab/README.md` with what the home lab repo must provide (see "Home lab side" below).
7. `install.sh`: detect whether the socket proxy is reachable or configured; warn with instructions if not, and don't fail. Must pass `shellcheck -S warning install.sh`.

## Home lab side (NOT in this repo: write it as a checklist in deploy/homelab/README.md, don't implement)
- `mem_limit`/`cpus` on every long-running service.
- Labels `dragonfly.control=true` and `dragonfly.url=...` on stoppable services. Never label dragonfly, tailscale, the socket proxy or the Beszel hub/agent.
- A wollomatic/socket-proxy service with the exact regex allowlist (give a ready-to-paste compose snippet), on an internal network only.
- Dozzle: remove `DOZZLE_ENABLE_ACTIONS` and its published port; put it behind oauth2-proxy with `DOZZLE_AUTH_PROVIDER=forward-proxy`.
- Beszel: enable Google OAuth on the PocketBase `users` collection (redirect `<beszel-url>/api/oauth2-redirect`), then `DISABLE_PASSWORD_AUTH=true` once Google login is confirmed.
- Later: host-level protection against non-container dev load (zram/earlyoom).

## Tests and validation
- Go tests with an httptest fake Docker API covering:
  - label filtering and sorting
  - rejecting unlabelled names, bad actions and foreign/missing Origin
  - the Glance-session check
  - the 404s when `DOCKER_PROXY_URL` is unset
  - the stopped-by-dashboard state and its exclusion from `homelab.yml`
  - prune reporting
- Run `go test ./...` and `go vet ./...` in a Go 1.27 container via Colima, plus shellcheck.
- Build the image and run it locally against the fake API (or a local socket proxy on Colima with a labelled test container). Check startup logs, desktop/mobile layouts and light/dark themes; take screenshots.
- Stop or remove temporary containers when done. Report what passed, what you couldn't verify, and what remains for the home lab repo.

Ask me before anything outward-facing or hard to reverse. If a decision above turns out to be impossible as stated (e.g. a Glance limitation), stop and tell me instead of working around it silently.
