# Dragonfly on a server of your own

A copy of the full Dragonfly dashboard can run on a server of your own. It shows everything
that runs there under **Apps › Dev**, A to Z, checks it with Gatus and alerts when something that
should be running stops. That covers containers and native services:

- **Every container**, however it was started (Compose, `docker run`, any installer), through
  Dragonfly's own locked-down socket proxy. New containers appear within a minute.
- **Native services** (systemd units, services listening on `127.0.0.1`), as soon as an installer
  describes them in a [service manifest](#service-manifests). A small user timer on the host checks
  them, because the container can't see them.

The cloud copies (Render, Modal, Koyeb) can't see a server, so their Dev tab shows only any extra
checks you add.

## Install

You need a Linux server with systemd, Docker Engine from Docker's repository (Compose 2.30 or
newer), `curl`, `openssl`, `python3` and, ideally, Tailscale. It has been tested on Linux servers.
As your normal user (not root, not sudo):

```bash
git clone https://github.com/kmuxa/dragonfly-public.git ~/apps/dragonfly && ~/apps/dragonfly/install.sh
```

Have these ready, or open them when asked:

- **A Google OAuth client.** The installer prints the steps and the exact redirect URI to add,
  `https://<server>.<tailnet>.ts.net:8882/oauth2/callback`.
- **The Google accounts allowed in.**
- **A dashboard password.** This is the second lock after Google; only its hash is stored.
- **Telegram (optional).** A bot token from @BotFather (`/newbot`). The installer finds your chat
  ID once you message the bot, and sends a test message.

It also asks whether your cloud copies already send Slack alerts for Live and Staging. If they
do, it turns those alerts off here so they don't arrive twice.

The installer then:

- generates the login cookie secret and the dashboard secret key;
- creates the manifest folder (`~/.config/services.d`) and the facts folder
  (`~/.local/state/dragonfly`) if they don't exist yet;
- joins the Docker network that most manifests name (or `services`), creating it if needed, so
  Gatus can reach health URLs by container name;
- creates the internal `docker-proxy` network for its socket proxy, and runs the proxy in the
  group that owns the Docker socket;
- installs and starts `dragonfly-facts.timer` (systemd `--user`), and lets your user timers run
  while you're logged out (`loginctl enable-linger`, which asks for sudo);
- installs and starts `dragonfly-control.path`, which carries out Start, Stop and Restart for
  native services (see [Native services](#native-services));
- builds the image (several minutes and about 1 GB of memory the first time);
- starts the container and waits for it to answer;
- shares it on your tailnet with `tailscale serve`, which asks for sudo;
- prints the address, how to log in, and what's left to do.

Run it again at any time: it keeps what's set and asks only for what's missing.

| Command | What it does |
|---|---|
| `./install.sh` | set up, or repair, everything |
| `./install.sh --status` | is it running and shared, how many services and checks, rejected manifests, how fresh the host facts are, which checks failed recently, does the socket proxy answer, which settings `.env` lacks |
| `./install.sh --env` | add settings that are new in `.env.example` to `.env`, blank, and say what each is for (install and `--update` do this too) |
| `./install.sh --update` | `git pull`, rebuild and restart |
| `./install.sh --version` | the running version, e.g. `1.0.0 (a1b2c3d)`, and whether it matches the code checked out here (`--status` shows it too) |
| `./install.sh --telegram` | set up or change Telegram alerts |
| `./install.sh --restart` | restart it, for example after editing your own checks |
| `./install.sh --remove` | stop and remove the container and the facts timer (settings are kept) |
| `--no-serve` | don't share over Tailscale (open it through `ssh -L 8882:localhost:8882 SERVER`) |

Settings live in two files, both ignored by Git:

- `.env` holds logins, alerts and optional widget tokens (`ICS_MINE`, `TODOIST_TOKEN`,
  `TMDB_TOKEN`); see `.env.example`. Run `./install.sh` after editing it.
- `deploy/server/.env` holds `SERVER_NAME` (default: the host name, the heading in Dev),
  `SERVICES_DIR` (default `~/.config/services.d`), `FACTS_DIR` (default `~/.local/state/dragonfly`),
  `MONITOR_NETWORK` (default: the network most manifests name, else `services`),
  `DOCKER_PROXY_NETWORK` (default `docker-proxy`) and `DRAGONFLY_PORT` (default `8882`). Set these
  as environment variables on the first run to change them, for example
  `DRAGONFLY_PORT=8883 ./install.sh`.

## Updating

```bash
cd ~/apps/dragonfly && ./install.sh --update
```

This pulls the latest code (`git pull --ff-only`), then runs the newly pulled installer, which
rebuilds the image, restarts the container and checks it comes back, with no questions asked. These
files are never in Git, so updating keeps them: `.env` (logins, password hash, secrets, alert
settings), `deploy/server/.env` (paths, network and port) and your checks in `deploy/server/custom/`.
The check history and the charts live in the `state` volume, so they survive an update too.

- **New settings:** a newer version may add optional settings to `.env.example`; the installer adds
  them to `.env`, blank, and says what each is for.
- **Local edits:** if the pull refuses because you changed a tracked file, keep your edit with
  `git stash`, run `./install.sh --update`, then `git stash pop`.
- **Repository moved:** if the project moves to a new address, point your copy at it with
  `git remote set-url origin NEW-URL`, then run `./install.sh --update`.

## What is checked, and when it alerts

The bridge looks at the server every 30 seconds, and straight away after a stop or start from the
page. It writes one Gatus check per service into `server.yml`, and Gatus reloads it whenever
it changes.

- **Containers.** Every running container is listed, and so are stopped ones whose restart policy is
  `always`, `unless-stopped` or `on-failure`. Finished one-off jobs, such as migrations, are left out.
  Each one is checked every minute: it must be running, and not unhealthy if it has a Docker health
  check. A health URL from its manifest (or its `svc.health` label) replaces that with a 2-minute
  `[STATUS] == 200` check.
- **Native services.** A manifest's `unit` must be `active`, and a loopback `healthUrl` must answer
  200. `dragonfly-facts.timer` checks both every minute; if it stops, these checks fail after three
  minutes and say so.
- **The internet.** A DNS lookup every 5 minutes (`INTERNET_CHECK`, default `1.1.1.1 example.com`;
  blank turns it off).

Only services meant to run all the time alert: containers with restart policy `always` or
`unless-stopped`, and native services with a unit or a health URL. A container started only when
needed (restart policy `no` or `on-failure`) is listed; while it runs it is checked without alerts, and once
its app stops it shows **Off** with no check. Override either way with the `svc.alert` label or a
manifest's `alert`. Alerts go to `SERVER_ALERT_TYPE` (default `telegram`), a comma-separated list
such as `telegram,slack`, with failure threshold 3, success threshold 2, and send on resolved. Live
and Staging alert through `GATUS_ALERT_TYPE` (default `slack`); a blank value turns them off.

## Service manifests

Any installer can describe what it installed by writing one JSON file per service into
`~/.config/services.d/` (or `SERVICES_DIR`), and removing it on uninstall. Dragonfly reads the
folder every 30 seconds, so nothing needs restarting. The files hold no secrets and must be
readable by others (`chmod 644`). A file that doesn't parse, or breaks a rule below, is logged and
skipped; `./install.sh --status` lists them.

```json
{
  "schema": 1,
  "id": "t3code",
  "description": "Coding agent web UI",
  "url": "https://server.example.ts.net:3773",
  "unit": "user:t3code.service",
  "healthUrl": "http://127.0.0.1:3773/"
}
```

| Key | Meaning |
|---|---|
| `schema` | required, `1` |
| `id` | required, unique: letters, digits, `.`, `_`, `-` (up to 64). Its check's name, and its card's when there is no `name` |
| `description` | shown under the name |
| `url` | its web page (**Open**) |
| `healthUrl` | `http(s)` address that must answer 200. On `127.0.0.1` or `localhost` the host timer checks it; otherwise Gatus does, from the shared Docker network |
| `unit` | a systemd unit that must be active: `user:name.service` or `system:name.service` (also `.timer`, `.socket`, `.mount`, `.path`) |
| `container` | the container name or Compose service it runs as, when that differs from `id`. The manifest then describes that container's row |
| `network` | the Docker network its `healthUrl` resolves on; the installer joins the one most manifests name |
| `group` | a heading of its own in Dev (default: `SERVER_NAME`) |
| `name` | how it is written on its card (default: made from `id`) |
| `parent` | the `id` of the service it belongs to, whose card then shows it as a part |
| `version` | shown on its card |
| `path` | its folder: the host timer measures its size once a day |
| `stats` | up to three figures for its card ([below](#figures-of-your-own)) |
| `icon` | `si:`, `di:`, `sh:` or `mdi:` name, or a URL ([default](#what-a-card-shows)) |
| `role` | `metrics` or `logs`: its `url` is the Metrics or Logs link on container rows in Dev (Logs expects a Dozzle-style `<url>/container/<id>`) |
| `alert` | `true` or `false`, overriding the default described above |

Unknown keys are ignored, so installers can add their own. A manifest matches a container when its
`container`, or its `id`, equals the container's name, Compose service or `svc.check` label; the two
then share one card. A `container` that names a whole Compose project instead describes its main container
(its `web`, `app`, `frontend`, `server` or `api` service).

### Figures of your own

`stats` puts up to three numbers of the app itself on its card, read every minute from a Prometheus page
or a JSON answer. The address must be on this server: a container's name, or a private IP address.

```json
"stats": {
  "type": "prometheus",
  "url": "http://imgproxy:8081/metrics",
  "items": [
    {"label": "requests", "metric": "requests_total"},
    {"label": "errors", "metric": "errors_total", "bad": true},
    {"label": "memory", "metric": "vips_memory_bytes", "unit": "bytes"}
  ]
}
```

With `"type": "json"`, give each item a `path` of keys separated by dots instead of a `metric`. The series
of one metric are added up, `"unit": "bytes"` is made readable, and `"bad": true` turns the number red
above zero.

## What a card shows

- **Figures.** Its own where Dragonfly knows them: `stats` from its manifest; for Diun, how many images
  have an update; for Beszel, its systems (needs `BESZEL_API_KEY`, below); for Dragonfly, its checks and
  cloud accounts. Otherwise its parts, response time, uptime, restarts and tasks.
- **CPU and memory** now and over the last hour, for containers and for systemd services alike. Point at a
  chart to read a value. CPU is the share of one CPU, as `docker stats` counts it.
- **Parts.** The other containers of its Compose project, and services that name it as their parent, each
  with its own buttons. Stop and Restart on the card act on every part, in an order that respects
  `depends_on`; Stop asks first when there is more than one.
- **Icon.** The manifest's `icon` or the `svc.icon` label; else the one known for its name or image; else
  its web page's own (asked once a day); else a guess from the image name; else its parent's or that of a related service
  (`shop-app` shares the one of `shop-dev`); else a letter.
- **Image** with the first 12 characters of its digest; point at it for all of it.

**Updates** come from [Diun](https://crazymax.dev/diun/): Dragonfly reads the list Diun keeps (its gRPC port
42286, over the shared Docker network) every five minutes, and never asks a registry itself. Give images you
build yourself the label `diun.enable=false`, or Diun asks a registry for them, and is refused, every day.

**Beszel:** create a read-only user in Beszel (0.22 or newer), add it to your systems, sign in as that user and
make a key under *Settings → API keys*. Put it in `.env` as `BESZEL_API_KEY` and run `./install.sh`. If Beszel
ever refuses the key, Dragonfly stops asking and tells you by Telegram.

## Container labels

Nothing needs a label. These are optional, on a service's Compose definition:

| Label | Effect |
|---|---|
| `svc.control=false` | hides the container everywhere |
| `svc.control=protect` | keeps its Stop/Start/Restart buttons off |
| `svc.control=true` | keeps its controls in Dev even when stopped |
| `svc.url=https://…` | links its name (otherwise a matching manifest's `url`) |
| `svc.health=http://…` | the health URL to check instead of the container state |
| `svc.alert=true\|false` | alert, or not, whatever its restart policy |
| `svc.group=…` | a heading of its own in Dev |
| `svc.name=…`, `svc.icon=…` | its name and icon on the card |
| `svc.app=…` | on an app's main container: the name of the whole app, when `svc.name` names only that part (Web, API) |
| `svc.stop-after=12h` | on an app's main container: the whole app stops by itself after running this long (from `1m`; hours and minutes, such as `1h30m`) |
| `svc.parent=<id>` | the service it belongs to, whose card then shows it |
| `svc.check=<id>[,<id>…]` | the manifest ids it serves, so stopping it pauses their checks too |

### Apps you only need now and then

Stopping an app on its card ends its processes, so its memory, CPU and swap are free at once; its volumes and
settings stay, and Start brings it back. For an app under development, say so in its Compose file, and it
doesn't stay on by accident:

```yaml
services:
  web:
    restart: on-failure # not started again after a reboot, and no alert while it is off
    labels:
      svc.stop-after: 12h # stops the whole app by itself
```

## Your own checks

To add checks of your own, put them in `*.yml` files in `deploy/server/custom/`. Those files are
ignored by Git, so private addresses stay out of the repository. The container copies them into
Gatus's config directory at startup, so run `./install.sh --restart` after editing them; a restart
keeps the check history. The generator only ever replaces its own files (`providers.yml`,
`runtime.yml`, `ui.yml`, `deployments.yml` and `server.yml`) and never touches these. Give each check
its own `group`, which appears as its own heading under Dev. On any other host, set
`GATUS_CUSTOM_DIR` or mount a folder at `/app/config/gatus.d`.

```yaml
# deploy/server/custom/network.yml
endpoints:
  - name: router
    group: Network
    url: "http://192.168.1.1"
    interval: 5m
    conditions: ["[STATUS] == 200"]
    alerts: [{ type: telegram }]
```

A check that is invalid, or that repeats the group and name of an existing check, stops Gatus from
starting. Check `./install.sh --status` after adding one.

## Container control

Every app's card on **Apps › Dev** (A to Z) carries its controls, and so does each of its parts. New
containers appear on their own, whichever stack started them, and you can stop, start or restart them. Stopping a container frees its RAM; neither stopping nor pausing frees disk, so
the foot of the tab also shows `docker system df` totals with a **Free up space** button, which
removes unused build cache and dangling images. The buttons are plain HTML forms and work without JavaScript.

A container stopped here is shown as **Stopped by you**. Its checks leave `server.yml` until it runs
again, so no alert is sent. Starting it from the dashboard clears the mark, and so does starting it
any other way: Dragonfly looks every minute. The marks are kept in the `state` volume, so they
survive a rebuild.

How it stays safe:

- Dragonfly never mounts the Docker socket. It talks only to its own socket proxy (the
  `socket-proxy` service in `compose.yml`) on an internal network, which accepts connections from
  `dragonfly` alone. The proxy allows container list, inspect and stats, the image list, `docker system df`, start,
  stop and restart, and the two prunes. Create, exec, delete and everything else are refused. Don't
  add another socket proxy to the `docker-proxy` network; `./install.sh --status` warns if there is one.
- Protected containers are shown without buttons: Dragonfly and its proxy, Tailscale, the Beszel
  hub and agent, and AdGuard Home (DNS for your devices). They're recognised by image, from any
  registry, or by container or Compose service name. Before every action, Dragonfly reads the
  container from Docker again and acts on its exact name and id.
- Every button press must come from the dashboard's own address (the `Origin` header must match
  `PUBLIC_URL`) and carry a valid dashboard password session, on top of the Google login.
- On the cloud copies, and anywhere `DOCKER_PROXY_URL` is unset, cards show no controls and the
  routes return 404.

### Native services

A native service whose manifest names a `unit`, and no `container`, gets **Start**, **Stop** and
**Restart** on its card too, with its systemd state, memory, CPU and tasks. A timer shows when its job last ran. The container can't reach systemd, so a
button press drops a small request file into `~/.local/state/dragonfly/requests` (mode `2770`,
your group; the container joins that group through `CONTROL_GID`). `dragonfly-control.path` sees it
and runs `control.py` as you, which:

- removes the request first, so it can never run twice, and ignores one older than two minutes;
- acts only on start, stop or restart, and only on the unit the manifest names: the request carries
  an id, never a unit;
- runs `systemctl [--user] --no-ask-password <action> -- <unit>` and writes the answer to
  `control.json` next to the host facts, then refreshes the facts, so the page shows the new state.

The dashboard waits up to 20 seconds for the answer and shows it at the top of the tab. A `system:`
unit needs a polkit rule or sudoers entry that lets you manage it; otherwise its buttons report
systemd's "Access denied". Stopping marks the service **Stopped by you** and pauses its check, as for
containers; it resumes once the unit is active again.

The host timer runs as you, reads only the manifest folder and the size of the folders it names, runs only `systemctl is-active` and
`systemctl show` for units that pass the rules above, and requests only loopback `http(s)` addresses, without following
redirects. The container gets the manifest and facts folders read-only and the requests folder
writable, and nothing else of yours.

Settings:

| Where | Setting | Meaning |
|---|---|---|
| `deploy/server/.env` | `DOCKER_PROXY_URL` | the socket proxy, default `http://socket-proxy:2375`; set it blank and run `./install.sh` to turn control and container discovery off (the proxy stops too) |
| `deploy/server/.env` | `DOCKER_GID`, `COMPOSE_PROFILES` | written by the installer: the Docker socket's group, and `control` to run the proxy |
| `.env` | `BESZEL_API_KEY`, `BESZEL_API_URL` | optional: Beszel's figures on its card ([above](#what-a-card-shows)); the address defaults to that of its health check |
| `.env` | `CONTROL_PROTECT` | optional: more container names or images to protect, comma-separated |
| `deploy/server/.env` | `DOCKER_PROXY_NETWORK` | the proxy's internal network, default `docker-proxy` (the installer creates it) |
| `.env` | `BESZEL_URL`, `DOZZLE_URL` | optional: Metrics (Beszel) and Logs (Dozzle) links on each row; when blank, Logs is `/logs` if Dragonfly serves Dozzle (below), otherwise the `url` of the manifest whose `role` is `metrics` or `logs` |
| `deploy/server/.env` | `LOGS_NETWORK`, `LOGS_UPSTREAM` | Dozzle's internal network, default `dragonfly-logs` (the installer creates it), and Dozzle's address on it: the installer finds it (`http://<service>:8080`) when blank; set it by hand for another name or port |

`./install.sh` and `./install.sh --status` check that the proxy answers. If it doesn't, they print
what to do and carry on; everything else works without it.

Give every long-running service `mem_limit` and `cpus`, so the bars show usage against a real
limit and one app can't starve the rest.

### Logs (Dozzle) behind Google login

Dragonfly serves Dozzle at `<PUBLIC_URL>/logs/`, behind the same Google login and Glance password
as the dashboard, and the Logs links on Dev rows open it there. Dozzle then needs no login of its
own: Dragonfly tells it who you are with `Remote-User` and `Remote-Email` headers, set from your
Google email, after dropping any your browser sent. Dozzle believes those headers, so it must be
reachable from Dragonfly alone: no published port, and only the internal `dragonfly-logs` network.

```yaml
services:
  dozzle:
    image: amir20/dozzle:v11
    environment:
      DOZZLE_AUTH_PROVIDER: forward-proxy
      DOZZLE_BASE: /logs
      DOZZLE_NO_ANALYTICS: "true"
    volumes: ["/var/run/docker.sock:/var/run/docker.sock:ro"]
    networks: [dragonfly-logs]   # no ports:
networks:
  dragonfly-logs:
    external: true
```

Use your `LOGS_NETWORK` if you changed it. Start Dozzle, then run `./install.sh` again: it finds
Dozzle on the network and sets `LOGS_UPSTREAM` (for the service above, `http://dozzle:8080`). A
manifest for Dozzle would use `"healthUrl": "http://dozzle:8080/logs/healthcheck"` and
`"network": "dragonfly-logs"`. Remove any other way in that Dozzle had before, such as a published
port or a reverse proxy, since anyone who reaches Dozzle directly can claim to be any user.

## Dragonfly Files (optional)

`./install.sh --files` adds phone backup and a file manager for all your cloud accounts: two
containers in this Compose project (profile `files`), **files-sync** (rclone) and
**files-browser** (OpenList). The file manager is served at `<PUBLIC_URL>/files/` behind the same
Google login and dashboard password, and the **Files** page
(`/storage`) shows and controls syncing. Like Dozzle, the file manager has no published port: it sits on the internal `files`
network with Dragonfly and files-sync only, and Dragonfly signs each request in as its admin.

| File | Settings |
|---|---|
| `~/.config/dragonfly/files/rclone.conf` | your cloud accounts (`./install.sh --files` runs `rclone config`) |
| `~/.config/dragonfly/files/files.json` | group A (library), group B (mirror), browse-only accounts, schedule |
| `deploy/server/.env` | `FILES_ENABLED`, `FILES_CONFIG_DIR`, `FILES_TZ`, `FILES_CACHE_SIZE`, and the generated `FILES_ADMIN_PASSWORD` and `FILES_WEBDAV_PASSWORD` |

`./install.sh --files-phone` makes the phone's files, and `./install.sh --files-off` turns it all
off, keeping your settings and files. Everything else (accounts, the phone, Telegram, WhatsApp,
safety rules, commands) is in [docs/files.md](../../docs/files.md).
