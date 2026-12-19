# Plan: home lab monitoring and Muxaase tabs

For a fresh session in this repository. Read `AGENTS.md` first and follow its local workflow
(Colima on macOS, Go tests in a Go 1.27 container, small resource limits).

**Before starting:** `dev` had uncommitted changes in `bridge/deployments.go`,
`bridge/deployments_test.go` and `docs/monitoring.md` when this plan was written. Commit or stash
them first so this work is a separate change.

## Background

The home lab repository (`kmuxa/homelab`) used to install its own Gatus. That has been removed:
Dragonfly is now the single monitoring and observability stack. The home lab's
`services/install.sh` instead writes an inventory, `~/homelab/services/monitoring.json`, after
every install, update and remove. Dragonfly must read it and watch every app listed, so a newly
installed home lab app is checked with no manual step. That was Gatus's best feature in the home
lab; this plan carries it, and Telegram alerts, over to Dragonfly.

### The inventory contract (schema 1)

```json
{
  "schema": 1,
  "host": "homelab",
  "tailnetName": "homelab.example.ts.net",
  "network": "homelab",
  "generatedAt": "2026-12-18T19:00:36Z",
  "services": [
    {"id": "beszel", "description": "Server and container monitoring with history", "port": 8090,
     "url": "https://homelab.example.ts.net:8090", "healthUrl": "http://beszel:8090/api/health"},
    {"id": "diun", "description": "Notices new image versions (never updates)", "port": null,
     "url": "", "healthUrl": ""}
  ],
  "checks": [
    {"id": "internet", "type": "dns", "server": "1.1.1.1", "queryName": "example.com", "queryType": "A"}
  ]
}
```

- `healthUrl` resolves only from a container on the external Docker network named in `network`.
  Empty means the app has no check (show it as "No check", don't generate one).
- `url` is the page to open (tailnet HTTPS, or `http://localhost:PORT` without Tailscale). Can be empty.
- Current apps: adguard-home, imgproxy, beszel, dozzle, diun, backrest. The list will grow.
- Tolerate unknown keys (the home lab may add fields); reject `schema` other than 1 with a clear log line.
- It contains no secrets, but does contain the tailnet name: don't commit a real copy.

What the old home lab Gatus did, to reproduce: one check per installed app every 2 minutes,
condition `[STATUS] == 200`, group `apps`; the internet check every 5 minutes as a DNS query
(`url: 1.1.1.1`, `dns: {query-name: example.com, query-type: A}`, condition
`[DNS_RCODE] == NOERROR`); Telegram alerts with failure threshold 3, success threshold 2,
send-on-resolved; and a user-owned extra-checks file that the generator never overwrites.

## Work items

### 1. Muxaase page: Live, Staging and Others as tabs

`config/pages/muxaase.yml` currently stacks two `custom-api` widgets, Live and Staging, on one page
below the Monitoring toolbar widget.

- Wrap them in a Glance `group` widget (tabs), in this order: **Live**, **Staging**, **Others**.
  Check the pinned Glance v0.8.6 docs for `group` (use `ctx7` per the user's global rules, or the
  v0.8.6 `docs/configuration.md`) and confirm `custom-api` widgets are allowed inside a group and
  that YAML anchors (`&deployments-template`) still work there.
- Keep the Monitoring toolbar (Open Gatus, refresh notice) outside and above the tabs.
- **Others** holds every check that is neither Live nor Staging: the home lab apps, the home lab
  internet check, and the Dragonfly mirror checks (Render, Modal, Koyeb in `config/gatus.yml`),
  which currently aren't shown on the page at all. Group them inside the tab with headings
  (Home lab, Dragonfly mirrors), reusing the `df-service-row` template.
- `assets/service-search.js` opens results "in their containing tabs and lists": make sure it
  switches to the right tab inside the new group, and set `data-context` to
  `Muxaase · Others · Home lab` etc. Update `tests/service-search.cjs` and
  `tests/dashboard-content.cjs`.
- `assets/home-refresh.js` (or whatever refreshes Muxaase every minute) must refresh content in
  the hidden tabs too, or at least the visible one, without losing the selected tab.
- Bump changed CSS/JS asset versions, as the repo already does.

### 2. Bridge: read the inventory and generate checks

- New setting `HOMELAB_INVENTORY` (path; unset means no home lab checks). Document it in
  `.env.example` and `docs/monitoring.md`.
- Extend the `bridge -gatus-config` generator to write a separate file, for example
  `homelab.yml`, next to `deployments.yml`: one endpoint per service with a `healthUrl`
  (group `Home lab`, 2 m, `[STATUS] == 200`), plus each `checks[]` entry of type `dns`
  (group `Home lab`, 5 m). Ignore unknown check types with a log line.
- **Auto-watch:** the generator runs once at startup today. Make the bridge watch the inventory
  (poll its mtime every 30 to 60 s is enough; no new dependency) and rewrite `homelab.yml` when it
  changes. Confirm in the pinned Gatus docs that Gatus reloads its config directory on change; if
  it doesn't, restart only the Gatus process.
- Expose the results to the page: either a third environment `others` in `/deployments`, or a new
  loopback endpoint. Prefer extending `/deployments` so the existing template and freshness logic
  (stale after 5 min, Awaiting first check) apply unchanged. Each home lab row: label from `id`,
  Open link from `url`, Status link to its Gatus endpoint, "No check" when `healthUrl` is empty.
- Tests (`bridge/*_test.go`, fixtures in `testdata/`): parsing, schema mismatch, unknown keys,
  empty `healthUrl`, missing file, the generated YAML, and regeneration after the file changes.

### 3. Where the checks run

`healthUrl` addresses only resolve on the home lab's `homelab` Docker network, so the embedded
Gatus on Render/Modal/Koyeb can't run them. The standalone recipe in `deploy/gatus/` was waiting for
a host; the home lab server is the natural one (port 8882 is free there now that its Gatus is gone).

- In `deploy/gatus/compose.yml`: join the external `homelab` network, mount
  `~/homelab/services/monitoring.json` read-only and set `HOMELAB_INVENTORY` to it. Note that the
  generator must keep running (to watch the file), not exit after one pass as `check-generator`
  does now.
- Keep `127.0.0.1:8882`. On the home lab, share it over Tailscale like the other apps
  (`sudo tailscale serve --bg --https=8882 http://127.0.0.1:8882`) instead of an SSH tunnel.
- **Decision for the user:** how the cloud dashboard's Muxaase page gets these results. Options:
  (a) run the whole Dragonfly container on the home lab too, (b) point the cloud dashboard's
  `GATUS_API_URL` at the home lab instance over Tailscale (needs Tailscale in the container),
  (c) show home lab results only in the standalone Gatus UI for now. Ask before building (a) or (b).

### 4. Telegram alerts

- Add a Telegram provider to the Gatus config alongside Slack:
  `alerting.telegram` with `token: "${TELEGRAM_BOT_TOKEN}"`, `id: "${TELEGRAM_CHAT_ID}"`,
  default alert enabled, send-on-resolved, failure 3, success 2. Gatus fails on an empty
  provider, so only include it when the token is set (the generator can write it).
- `GATUS_ALERT_TYPE` takes one provider today; make it a comma-separated list (default `slack`)
  so a check can alert to both. Home lab checks default to `telegram`.
- Port the home lab's setup helper as `deploy/gatus/telegram-setup.sh`: ask for the BotFather
  token (hidden), validate it with `getMe`, ask the user to message the bot, read the chat ID from
  `getUpdates`, send a test message, then write `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_ID` to the
  `.env` (mode 600). Pass the token to curl through stdin (`curl -K -`) so it never shows in `ps`.
  If `~/homelab/services/telegram.env` exists (`TOKEN=…`, `CHAT_ID=…`), offer to reuse that bot.
  The home lab still uses that file for Diun, so read it, never move it.
- Add both variables to `.env.example`, without values.

### 5. Your own extra checks

The home lab had a `custom.yaml` that the generator never touched. Document the Dragonfly
equivalent in `deploy/gatus/README.md`: an extra `*.yml` in the Gatus config directory that the
generator doesn't own (make sure the generator only replaces the files it writes).

### 6. Docs

Update `docs/monitoring.md` (Others tab, home lab inventory, Telegram, alert type list),
`deploy/gatus/README.md` (home lab host, network, inventory mount, Tailscale sharing, Telegram
setup) and `AGENTS.md` if the page structure description changes.

## Validation

- `go test ./...`, `go vet ./...` in `bridge/` (Go 1.27 container through Colima).
- `node tests/service-search.cjs` and `node tests/dashboard-content.cjs`.
- Build and run the container locally; check Muxaase: three tabs, Others shows home lab rows from a
  sample inventory, search jumps into the right tab, desktop and mobile, light and dark themes.
- `docker compose -f deploy/gatus/compose.yml config -q`; start it against a sample inventory,
  add a service to the file and confirm a new check appears without restarting anything.
- Telegram: run the setup script with a real bot, stop a home lab app and confirm the alert and the
  resolved message arrive.
- Stop Colima and remove temporary containers when done.

## Done when

- Muxaase shows Live, Staging and Others as tabs, with nothing left outside them except the toolbar.
- Installing a new home lab app with `install.sh` makes it appear in Others and in Gatus, unprompted.
- Home lab failures reach Telegram; existing Slack alerts still work.
- Changes committed in this repository with short imperative subjects (see `AGENTS.md`).
