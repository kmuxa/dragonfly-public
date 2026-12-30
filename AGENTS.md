# Repository Guidelines

## External services: never raise an alarm (top priority)

Dragonfly acts with people's real accounts: cloud storage, Google, Telegram, Todoist, calendars, status pages and feeds. **Nothing in it may behave in a way that could get an account flagged, rate-limited, locked or suspended.** This outranks every feature and convenience, for all outside services, in code, tests and anything you run by hand. It happened once: an expired 2FA code was retried every minute for ten hours, and the provider began refusing sign-ins.

- **A refusal is final.** After a refused sign-in, 401, 403, 429, "too many", a lock or an answer you don't recognise: stop, report, wait for the user. Never retry it on a timer, at a restart, or by falling back to another route.
- **Report it.** Say once, through the Telegram bot (and the dashboard), what was paused, why, and the next step. Then only the user's own action resumes it.
- **Only silence may be retried** (timeouts, DNS, 5xx): a few times, further and further apart, then pause and report. Persist the count, so a restart or a crash loop can't start it over.
- **Few contacts.** Reuse one signed-in session, cache, space and limit requests, and keep a hard limit that stops everything if something goes wrong. Respect `Retry-After` and each provider's terms (accounts per person, automation); if a feature may break them, keep it off until the user confirms.
- **Every loop, timer, health check, restart policy and library default** (rclone retries by itself, for one) that reaches outside needs this check in review, and a test that counts contacts after a refusal, such as `test_a_refusal_is_never_retried`.
- **If something running looks risky, pause it first**, then tell the user the reason and how to resolve it.
- Tests and experiments use local stand-ins, never real providers or accounts.

It lives in `deploy/files/dragonfly_files.py` (account states, `pace`, `report`), `deploy/files/sync_engine.py` (`failed`; `RefusalTest` counts contacts), `deploy/files/phone/dragonfly-backup.sh` (`paused`), `install.sh` (`files_connect`) and `bridge/guard.go`. Requests from the bridge to anything but the user's own deployments go through a `newGuard` client.

## Project Structure & Module Organization

Dragonfly is a Glance dashboard behind Google authentication. `entrypoint.sh` starts oauth2-proxy, Glance, and a Go calendar bridge in one container; only the proxy is externally accessible.

- `config/glance.yml`: shared settings and page includes.
- `bridge/ui/` and `bridge/ui.go`: the HTML of Home's first row, the Apps cards and the Platforms tiles, included by Glance as extension widgets; `apps.go` groups services into apps, `stats.go` reads their figures, `history.go` and `host.go` measure, `icons.go` finds icons. `lastgood.go` and `pagecopy.go` answer from memory and refresh behind the answer: a page must never wait for an outside service. Every colour on every page comes from the roles at the top of `assets/dragonfly.css`.
- `config/pages/`: Home, Apps (`apps`), Platforms (`platforms`) and Files (`storage`, since `/files/` is the file manager; `entrypoint.sh` leaves it out when Files is off) YAML layouts. Apps shows Live, Staging and Dev as tabs; Dev cards carry container and native-service controls.
- `assets/`: dashboard CSS, branding images, and icons.
- `bridge/`: independent Go module converting ICS feeds into JSON; calendar, provider, news, deployment, server-discovery, and container-control tests live in `*_test.go`, with fixtures in `testdata/`.
- `config/monitoring.json`: non-secret provider inventory with example deployments (a user's own list goes in the Git-ignored `config/monitoring.local.json`, used instead when present), environment-specific deployments, dependency mappings, and news sources.
- `Dockerfile`, `render.yaml`, and `deploy/`: container build and Render, Koyeb, and Modal deployment configuration; `install.sh` sets up and runs the dashboard on a server of your own from `deploy/server/`: it discovers every container, reads service manifests (`~/.config/services.d/*.json`), installs the `dragonfly-facts.timer` host timer (`deploy/server/facts.py`, tested by `test_facts.py`: `cd deploy/server && python3 -m unittest test_facts`) for native services and `dragonfly-control.path` (`deploy/server/control.py`) to start, stop and restart them, and sets up Telegram alerts. Check it with `shellcheck -S warning install.sh`.
- `deploy/files/`: Dragonfly Files, opt in with `./install.sh --files` (compose profile `files`): `dragonfly_files.py` (the files-sync service: accounts and their pauses, schedule, Keep sorting, Telegram bot, OpenList setup and search index), `sync_engine.py` (compares and syncs the library and the mirror through the rclone that is already signed in), `files_control.py` (what the Files page, bot and commands ask of it, and its internal HTTP API), `whatsapp_export.py`, their `test_*.py`, the image's `Dockerfile`, and `phone/dragonfly-backup.sh` (Termux). The bridge's `files.go` serves the file browser at `/files/` and the Dev tab's Files line; `files_control.go` serves `/api/files/` for the Files page (`assets/files.js`, icons in `assets/files-icons.svg`) and reports what you change in the file manager. Guide: `docs/files.md`.

## Build, Test, and Development Commands

Run these from the repository root unless indicated:

- Always use resources efficiently for every subsequent local run, build, and test request. On macOS, use Colima with the Docker runtime (`colima start --runtime docker --cpu 2 --memory 2`, then `docker context use colima`); never start or use Docker Desktop. On Linux, use the Docker CLI directly against the native Docker engine, without Colima.
- On macOS, confirm Colima is running and the Docker context is `colima` before running containers or tests; run Go tests in a Go 1.27 container through Colima. On Linux, use the Docker CLI directly for container runs and tests. Reuse existing images and build caches, run focused checks first, avoid duplicate stacks and unnecessary rebuilds, and stop/remove temporary containers when finished. Stop Colima when no local workloads need it; leave requested app sessions running.
- `cp .env.example .env`: prepare local configuration; fill in required values. Use `PUBLIC_URL=http://localhost:8000` and `OAUTH2_PROXY_COOKIE_SECURE=false` locally. After pulling, `./install.sh --env` adds settings new in `.env.example`, blank.
- `docker build -t dragonfly .`: build the complete dashboard image.
- `docker run --rm --name dragonfly-local --cpus 1 --memory 512m --env-file .env -p 127.0.0.1:8000:8000 dragonfly`: serve the dashboard at `http://localhost:8000`.
- Inside `bridge/`, run `go test ./...` for tests, `go test -cover ./...` for coverage, and `go vet ./...` for static checks. Its `go.mod` requires Go 1.27.0.
- Dragonfly Files: `docker build -t dragonfly-files:test deploy/files`, then `docker run --rm -v "$PWD/deploy/files":/src -w /src --entrypoint python3 dragonfly-files:test -m unittest` (rclone's local backend stands in for cloud accounts). Check the phone script with `shellcheck -S warning deploy/files/phone/*.sh` and its test, `docker run --rm -v "$PWD/deploy/files":/src:ro --entrypoint sh dragonfly-files:test /src/phone/test_backup.sh`.

## Coding Style & Naming Conventions

Dragonfly is published as a public repository, so it must work for most users: decide defaults, requirements, messages and docs by what works on any Linux server, not by one machine's setup, distribution, hostnames, ports or other installed apps. Detect and let users override instead of hard-coding; it's fine to say what it has been tested on (Linux servers).

Use two-space indentation for YAML, CSS, and shell, four spaces for Python, and `gofmt` formatting for Go. No dedicated lint configuration is checked in.

Use lowercase, hyphenated page filenames and slugs, such as `third-parties.yml`. New page files start with `- name:`; register them under `pages:` in `config/glance.yml` and add matching accent selectors in `assets/dragonfly.css`. Keep custom CSS classes under the existing `df-` prefix.

## Testing Guidelines

Bridge tests use Go's `testing` and `net/http/httptest`; name files `*_test.go` and functions `TestXxx`. Cover recurrence, all-day dates, filtering, limits, and missing feeds when changing calendar behavior. No minimum coverage threshold is configured.

For layout changes, run the container, inspect startup errors, and check desktop/mobile layouts and all six themes; `tests/*.cjs` (Playwright) check search, tabs, themes and overflow against a preview.

## Versioning

`VERSION` holds the release number (semantic versioning). The image bakes it in with the git commit (`/app/version`, e.g. `1.0.0 (a1b2c3d)`), shown in the page footer, by `./install.sh --version`/`--status`, and at startup. Bump `VERSION` in the commit that changes behaviour users notice: patch for fixes, minor for features, major for breaking changes (renamed pages, removed settings).

## Commit & Pull Request Guidelines

Use a short imperative subject, such as `Serve Dozzle at /logs behind Google login`. PRs should explain the change, list validation performed, link relevant issues, and include screenshots for visual changes.

There are no `dev` or `staging` branches. Work on a branch named for the task (e.g. `dozzle-google-login`), branched from `main`, and merge it into `main` when done.

## Security & Configuration

Keep credentials and private ICS URLs in environment variables; `.env` is ignored. Document new variables in `.env.example`. Preserve loopback bindings for Glance and the bridge, and keep production cookies secure.
