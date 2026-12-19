# Repository Guidelines

## Project Structure & Module Organization

Dragonfly is a personal Glance dashboard behind Google authentication. `entrypoint.sh` starts oauth2-proxy, Glance, and a Go calendar bridge in one container; only the proxy is externally accessible.

- `config/glance.yml`: shared settings and page includes.
- `config/pages/`: Home, Apps (`apps`), and Platforms (`platforms`) YAML layouts. Apps shows Live, Staging and Dev as tabs; Dev rows carry container and native-service controls.
- `assets/`: dashboard CSS, branding images, and icons.
- `bridge/`: independent Go module converting ICS feeds into JSON; calendar, provider, news, deployment, server-discovery, and container-control tests live in `*_test.go`, with fixtures in `testdata/`.
- `config/monitoring.json`: non-secret provider inventory, environment-specific deployments, dependency mappings, and news sources.
- `Dockerfile`, `render.yaml`, and `deploy/`: container build and Render, Koyeb, and Modal deployment configuration; `install.sh` sets up and runs the dashboard on a server of your own from `deploy/server/`: it discovers every container, reads service manifests (`~/.config/services.d/*.json`), installs the `dragonfly-facts.timer` host timer (`deploy/server/facts.py`) for native services and `dragonfly-control.path` (`deploy/server/control.py`) to start, stop and restart them, and sets up Telegram alerts. Check it with `shellcheck -S warning install.sh`.

## Build, Test, and Development Commands

Run these from the repository root unless indicated:

- Always use resources efficiently for every subsequent local run, build, and test request. On macOS, use Colima with the Docker runtime (`colima start --runtime docker --cpu 2 --memory 2`, then `docker context use colima`); never start or use Docker Desktop. On Linux, use the Docker CLI directly against the native Docker engine, without Colima.
- On macOS, confirm Colima is running and the Docker context is `colima` before running containers or tests; run Go tests in a Go 1.27 container through Colima. On Linux, use the Docker CLI directly for container runs and tests. Reuse existing images and build caches, run focused checks first, avoid duplicate stacks and unnecessary rebuilds, and stop/remove temporary containers when finished. Stop Colima when no local workloads need it; leave requested app sessions running.
- `cp .env.example .env`: prepare local configuration; fill in required values. Use `PUBLIC_URL=http://localhost:8000` and `OAUTH2_PROXY_COOKIE_SECURE=false` locally. After pulling, `./install.sh --env` adds settings new in `.env.example`, blank.
- `docker build -t dragonfly .`: build the complete dashboard image.
- `docker run --rm --name dragonfly-local --cpus 1 --memory 512m --env-file .env -p 127.0.0.1:8000:8000 dragonfly`: serve the dashboard at `http://localhost:8000`.
- Inside `bridge/`, run `go test ./...` for tests, `go test -cover ./...` for coverage, and `go vet ./...` for static checks. Its `go.mod` requires Go 1.27.0.

## Coding Style & Naming Conventions

Dragonfly is published as a public repository, so it must work for most users: decide defaults, requirements, messages and docs by what works on any Linux server, not by one machine's setup, distribution, hostnames, ports or other installed apps. Detect and let users override instead of hard-coding; it's fine to say what it has been tested on (Linux servers).

Use two-space indentation for YAML, CSS, and shell, four spaces for Python, and `gofmt` formatting for Go. No dedicated lint configuration is checked in.

Use lowercase, hyphenated page filenames and slugs, such as `third-parties.yml`. New page files start with `- name:`; register them under `pages:` in `config/glance.yml` and add matching accent selectors in `assets/dragonfly.css`. Keep custom CSS classes under the existing `df-` prefix.

## Testing Guidelines

Bridge tests use Go's `testing` and `net/http/httptest`; name files `*_test.go` and functions `TestXxx`. Cover recurrence, all-day dates, filtering, limits, and missing feeds when changing calendar behavior. No minimum coverage threshold is configured.

For layout changes, run the container, inspect startup errors, and check desktop/mobile layouts and light/dark themes.

## Versioning

`VERSION` holds the release number (semantic versioning). The image bakes it in with the git commit (`/app/version`, e.g. `1.0.0 (a1b2c3d)`), shown in the page footer, by `./install.sh --version`/`--status`, and at startup. Bump `VERSION` in the commit that changes behaviour users notice: patch for fixes, minor for features, major for breaking changes (renamed pages, removed settings).

## Commit & Pull Request Guidelines

The existing commit uses a short imperative subject: `Add personal Glance dashboard with Google auth`. Follow that style. PRs should explain the change, list validation performed, link relevant issues, and include screenshots for visual changes.

There are no `dev` or `staging` branches. Work on a branch named for the task (e.g. `dozzle-google-login`), branched from `main`, and merge it into `main` when done.

## Publishing to the public repository

Servers install and update from `kmuxa/dragonfly-public` (`./install.sh --update` pulls its `main`). Its history is separate from this repository's: the files match `main`, but no commits are shared. Locally it is the `public` remote, tracked by the `public-main` branch. After `main` is pushed, publish the new `main` commits by cherry-picking them (skip merge commits), then check that nothing differs:

```bash
git fetch public && git checkout public-main && git merge --ff-only public/main
git cherry-pick $(git rev-list --reverse --no-merges <last-published-main-commit>..main)
git diff main public-main --stat   # must print nothing
git push public public-main:main
```

The last published `main` commit is the one whose subject matches the tip of `public/main`. Never push `main` or a task branch to `public`, and never merge between the two histories.

## Security & Configuration

Keep credentials and private ICS URLs in environment variables; `.env` is ignored. Document new variables in `.env.example`. Preserve loopback bindings for Glance and the bridge, and keep production cookies secure.
