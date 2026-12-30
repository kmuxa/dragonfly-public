# Dragonfly

A dashboard built on [Glance](https://github.com/glanceapp/glance), behind a Google login,
running from one Docker image on Render and Modal (Koyeb optional). Phone-first.

| Page | What's on it | Accent |
|---|---|---|
| **Home** | search, greeting with your next event and other cities' time, the machine's CPU, memory, disk and temperature, calendar, my events, todo, remote jobs, reads (AI · code · tech · business · education · jobs), Social · AI voices, videos, new TV by genre, GSE + global markets, scripture of the day | theme palette |
| **Apps** (`/apps`) | Live, Staging and Dev tabs. Live and Staging: Websites, then the backend app with its dependencies under its own name, then Standalone backends, each A to Z with its latest checks. Dev: one card per app on the server (containers, native services, your own checks), A to Z, with its key figures, an hour of CPU and memory, its parts, and Open, Status, Metrics, Stop, Restart and Logs | theme palette |
| **Platforms** (`/platforms`) | Providers by category (AI, Databases, Everyday, Hosting & Compute, Money, Security, Storage), A to Z, then Media | theme palette |

Search on every page indexes the authenticated dashboard's widget names, loaded article titles and
summaries, video titles/channels, tasks, jobs, events, service/dependency cards and bookmarks. It includes
inactive tabs and collapsed items, without downloading linked pages or transcripts. Every query word
must match; titles and the current page rank first. Results identify the page, widget and item type.
Selection opens the containing tab, expands the list, scrolls and highlights a stable anchor. Arrow
keys and Enter select results; Escape closes the panel. Other pages load lazily; partial results remain
available with retry. Refreshes rebuild the affected index while preserving the query.

On a phone each page shows one column at a time; swipe with the pills at the bottom. **Share → Add to Home
Screen** makes it open like an app.

---

## Day-to-day changes: edit `.env`, not YAML

Private URLs and credentials belong in `.env` locally or the host's environment/secrets UI.
Public defaults are in [`config/defaults.env`](config/defaults.env). Categories, deployment relationships,
health-field mappings and announcement sources are in [`config/monitoring.json`](config/monitoring.json).
Layouts and the existing RSS/YouTube sources remain in [`config/pages/`](config/pages).

Host environment values override defaults. An explicitly blank override disables its default or legacy
fallback. Unconfigured deployments stay visible as **Not set up**, with how to set them up.
Restart the container after changing environment variables or monitoring metadata.

See [monitoring and feed setup](docs/monitoring.md) for the complete inventory, URL overrides, Live/Staging
isolation, health mappings, legacy fallbacks, source verification and API/cache behavior.

- `SVC_<ID>_URL`, `_STATUS_URL`, `_STATUS_API`, `_LABEL`, `_ICON` customize Platforms tiles.
- `SVC_<ID>_NEWS_RSS` and `_NEWS_URL` remain available to the private provider-news API; its Home group was removed.
- `SOCIAL_<ID>_RSS` enables Sam Altman, OpenAI, Anthropic, Google DeepMind or Hugging Face feeds.
  Blank feeds show a setup hint without contacting X.
- `DEPLOY_<LIVE|STAGING>_<ID>_URL`, `_STATUS_URL`, `_HEALTH_URL`, `_HEALTH_TOKEN` configure deployments.
- `GATUS_SLACK_WEBHOOK_URL` retains scheduled check alerts. Private backend credentials use bearer tokens.

Platforms lists every category A to Z, each provider A to Z within it, then Media. Firebase Cloud Messaging has product-specific status. Each tile opens the platform and shows its
state and latency, with a link to its status page; point at the state for the details and when it was checked. Provider APIs report operational status; plain HTTP checks
explicitly describe reachability. A reachable status website alone leaves service health **Unknown**.

Themes, in the picker at the top right: **Wolf** (the default), **Midnight**, **Aurora**, **Dusk**, **Daylight** and **Paper**.
Your choice persists across pages and automatic refresh. `HOME_CLOCKS` sets the other cities on Home.

Home preserves the existing news sources and adds Reddit Atom feeds to AI, Code, Tech, Business and
Education. Service news has Money, Security, AI, Storage, Everyday, Hosting & Compute and Databases tabs, with source names,
publication times and expandable announcement/setup links. Existing collapse limits and caching remain.

---

## How it works

```
phone ──https──► oauth2-proxy :$PORT    Google login; only ALLOWED_EMAILS get in
                     └─► bridge gateway :7802
                            ├─► glance :8080   dashboard (password = second lock)
                            │      └─► bridge API :7801   calendars · tasks · markets · status · deployments · news
                            └─► gatus :8082    /gatus/ UI, scheduled checks and optional Slack alerts
```

Only oauth2-proxy is reachable from outside. [`entrypoint.sh`](entrypoint.sh) loads `defaults.env`,
defaults other `${VAR}` references to empty, starts four processes and exits if any dies. All other
listeners stay on loopback. `/ping` is public for host health checks. `/gatus/`, its assets, badges and
APIs require Google login; dashboard pages also retain the Glance password lock.

Gatus checks your own Live and Staging deployments (listed in `config/monitoring.local.json`, see
[monitoring](docs/monitoring.md#configuration-and-overrides)) and, on a copy running on a server, every
container and native service there ([recipe](deploy/server/README.md)); external provider checks are removed.
Platforms cards continue to show their existing provider status, Render's included. Gatus v5.37.0 is built from a verified pinned source archive, with its Vue frontend compiled for
`/gatus/` using [`build/gatus-prefix.patch`](build/gatus-prefix.patch). There is no request-time JavaScript
rewriting. Apps refreshes deployment content every minute while visible; checks run every two
minutes. **Waiting for the first check**, **Stale** and **Not set up** distinguish actual
measurements from configuration. The CPU, memory, disk and temperature on Home and Dev are the whole
machine's (on a cloud host, the virtual machine around the container). The bridge draws the cards itself
(`bridge/ui/`); every colour comes from the roles at the top of `assets/dragonfly.css`
([themes](docs/monitoring.md#themes)).

A [standalone Gatus recipe](deploy/gatus/README.md) provides bounded Compose services, persistent SQLite,
loopback access, SSH tunnelling and backups. Host selection, provisioning and switching Dragonfly to
that instance remain deferred. Render and Modal deployment settings are unchanged.

## Install it as an app

Dragonfly is installable, so it opens in its own window without browser tabs or an address bar.
Sign in once in your browser, then:

- **Chrome, Edge, Brave (desktop):** the install icon in the address bar, or menu → *Install Dragonfly*.
- **Android (Chrome):** menu → *Install app*.
- **iPhone/iPad (Safari):** Share → *Add to Home Screen*.
- **Firefox on desktop** can't install web apps; use a Chromium browser, or `chromium --app=<your URL>`.

Glance supplies the app manifest and icon. Dragonfly lets only `/manifest.json`, `app-icon.png` and
`logo.svg` skip the Google login, because a browser fetches them without your cookie; every other page still needs it.
Installing needs HTTPS (or `localhost`). There is no offline mode: the dashboard shows live data.

## Run locally

Use Colima on macOS for all local container runs, builds and tests; keep Docker Desktop closed.
On Linux, use the Docker CLI with the native Docker engine. Start with modest resource limits,
reuse images and build caches, and remove temporary test containers when finished.

```bash
# macOS only; Linux uses Docker directly without this step.
colima start --runtime docker --cpu 2 --memory 2
docker context use colima
```

```bash
cp .env.example .env   # fill in; PUBLIC_URL=http://localhost:8000 and OAUTH2_PROXY_COOKIE_SECURE=false
./install.sh --env     # later: add settings that are new in .env.example, blank
```
```bash
docker build -t dragonfly .   # rebuild only when application inputs change
docker run --rm --name dragonfly-local --cpus 1 --memory 512m \
  --env-file .env -p 127.0.0.1:8000:8000 dragonfly
```
Invalid config → the container exits and prints the line at fault.

Stop the app with `docker stop dragonfly-local`. On macOS, run `colima stop` when no other
local containers are needed. Leave Colima running while using the dashboard.

## Install on a server of your own (one command)

On a Linux server with systemd and Docker (Compose 2.30 or newer) and, ideally, Tailscale, as your
normal user (tested on Linux servers; see [requirements](deploy/server/README.md#install)):

```bash
git clone https://github.com/kmuxa/dragonfly-public.git ~/apps/dragonfly && ~/apps/dragonfly/install.sh
```

It asks only for what it needs: your Google OAuth client (with the exact redirect URI to add), the
Google accounts allowed in, a dashboard password, and optionally a Telegram bot token for alerts.
It generates the other secrets, builds the image, starts it, shares it on your tailnet at
`https://<server>.<tailnet>.ts.net:8882` and tells you what to do next.

Everything that runs on the server then appears under **Apps › Dev**, A to Z, within a minute, with
nothing to restart. That covers every container, however it was started, and every native service
that an installer describes in a [service manifest](deploy/server/README.md#service-manifests)
(`~/.config/services.d/*.json`). Services meant to run all the time alert when they go down.
Each app's card there shows its key figures, RAM and CPU, and stops, starts and restarts it through
Dragonfly's own locked-down socket proxy; the dashboard, tailnet, DNS and metrics containers are
protected ([container control](deploy/server/README.md#container-control)). Native services whose
manifest names a `unit` get the same buttons, carried out on the host by `dragonfly-control.path`. Safe to run again;
`--status`, `--update`, `--telegram` and `--remove` cover the rest. See [deploy/server](deploy/server/README.md).

**Dragonfly Files (optional):** `./install.sh --files` backs up your Android phone's camera and the
things you choose to keep to free cloud accounts over Wi‑Fi. It keeps a second copy, mirrored from one group
of accounts to another, keeps every account active with a monthly check, and puts every account in
one searchable file manager at `/files/`. The **Files** page shows and controls syncing. Nothing is
stored on the server. See [docs/files.md](docs/files.md).

**Version:** every page's footer shows the running version, `VERSION` plus the git commit it was
built from, e.g. `Dragonfly 1.0.0 (a1b2c3d)`. On a server, `./install.sh --version` (or `--status`)
shows it too and warns when it differs from the checked-out code; `docker compose logs` prints it at
startup.

**Updating:** `cd ~/apps/dragonfly && ./install.sh --update` pulls the latest code, rebuilds and restarts.
Your `.env` settings and custom checks are kept; only the Gatus check history starts fresh. See
[Updating](deploy/server/README.md#updating).

## Deploy to the cloud

### 1. Google login (once)
1. [Google Cloud Console](https://console.cloud.google.com/apis/credentials) → project → **OAuth consent screen**:
   External, add yourself as a test user.
2. **Credentials → Create OAuth client ID → Web application**, redirect URIs one per host:
   `https://dragonfly.onrender.com/oauth2/callback`, `https://<workspace>--dragonfly.modal.run/oauth2/callback`,
   `http://localhost:8000/oauth2/callback`.
3. Client ID/secret → `OAUTH2_PROXY_CLIENT_ID/SECRET`. Turn on 2-Step Verification on the Google account: that's the MFA.

```bash
docker run --rm glanceapp/glance:v0.8.6 secret:make
```
```bash
docker run --rm glanceapp/glance:v0.8.6 password:hash 'choose-a-password'
```

### 2. Render — Dashboard → **New → Blueprint** → this repo. [`render.yaml`](render.yaml) creates the service and asks for each secret.
### 3. Modal
```bash
pip install modal && modal setup && modal secret create dragonfly --from-dotenv .env && modal deploy deploy/modal_app.py
```
### 4. Koyeb — [`deploy/koyeb.md`](deploy/koyeb.md). Note: since Feb 2026 new Koyeb accounts need a paid plan.

### Hosting matrix (checked Oct 2026)

| Host | Dragonfly | Media stack (Jellyfin, torrents) | Notes |
|---|---|---|---|
| **Render** free | ✓ | ✗ | sleeps after 15 min (30–60 s wake); no disk; 750 h = one service |
| **Modal** | ✓ | ✗ | scale-to-zero, seconds to wake; secrets via `modal secret` |
| **Koyeb** free | ✓ (existing accounts) | ✗ | new accounts need Pro |
| **Azure** App Service F1 / Container Apps | ✗ (60 CPU-min/day; 50 vCPU-h/month) | ✗ | not always-on |
| **Red Hat Developer Sandbox** | ✗ | ✗ | 30-day resets |
| **Oracle Always Free ARM VM** | ✓ | ✓ | 2 OCPU/12 GB/200 GB; the only free always-on box |
| **Hetzner CX22** ~€4/mo | ✓ | ✓ | paid shortcut |

The media stack is prepared in [`media/`](media) for when a VM exists. The multi-source mirror tracker
you described is designed in [`docs/mirror-tracker.md`](docs/mirror-tracker.md).

## Troubleshooting

| Symptom | Fix |
|---|---|
| "environment variable X not found" | a `${X}` is referenced outside `config/`; set it or move it |
| `redirect_uri_mismatch` | add `<PUBLIC_URL>/oauth2/callback` to the OAuth client |
| 403 after Google login | account isn't in `ALLOWED_EMAILS` |
| Widget says "Set …_TOKEN" / "Set ENV_…" | fill that variable |
| Deployment is Unknown | configure its environment-specific URL/health URL; wait for a Gatus check |
| TV tab empty | TMDB keyword ids: `https://www.themoviedb.org/search/keyword?query=<word>`, id is in the URL; set `TV_<CAT>_KEYWORDS` |
| Todo missing / unavailable | Check the notice and server-side `TODOIST_TOKEN`; all incomplete tasks are loaded through API v1 cursor pagination, including tasks without a due date. See [Home diagnostics](docs/home-integrations.md). |
| An icon is just a letter | give the service an `icon` in its manifest or a `svc.icon` label |
| GSE unavailable / stale | Kwayisi has a dedicated 30-second deadline; successful quotes are cached for 30 minutes. Previous quotes retain their timestamp after failures. `GSE_SYMBOLS` selects GSE tickers. See [Home diagnostics](docs/home-integrations.md). |

## Credits

Theme photos from [Pexels](https://www.pexels.com): the wolf by Matej, [night sky](https://www.pexels.com/photo/starry-night-sky-above-mountain-silhouette-39019581/)
by ZhiCheng Zhang, [northern lights](https://www.pexels.com/photo/aurora-borealis-1938351/) by Tobias Bjørkli,
[dusk](https://www.pexels.com/photo/purple-twilight-sky-3967143/) by Tove Liu and
[misty mountains](https://www.pexels.com/photo/misty-mountains-10989215/) by Marina Solis. Font: [Inter](https://rsms.me/inter/),
SIL Open Font License. Icons: [Dashboard Icons](https://github.com/homarr-labs/dashboard-icons),
[selfh.st](https://selfh.st/icons/), [Simple Icons](https://simpleicons.org) and [Material Design Icons](https://pictogrammers.com/library/mdi/);
names and logos belong to their owners.
