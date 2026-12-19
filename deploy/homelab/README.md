# Dragonfly on the home lab

The home lab no longer runs its own Gatus. Instead, a copy of the full Dragonfly dashboard runs on
the home lab server. It joins the home lab's Docker network, so its Gatus can reach each app's
health check, and it watches the inventory that the home lab's `services/install.sh` writes after
every install, update and remove. A newly installed app appears under **Muxaase › Others › Home
lab** and in Gatus within a minute, with nothing to restart. The cloud copies (Render, Modal, Koyeb)
can't reach the home lab network, so their Others tab shows only the Dragonfly mirrors and any
extra checks.

## Install

You need an Ubuntu server (24.04 or 26.04) with Docker from Docker's repository (Compose 2.30 or
newer) and, ideally, Tailscale. The [kmuxa/homelab](https://github.com/kmuxa/homelab) setup
provides both. As your normal user (not root, not sudo):

```bash
git clone https://github.com/kmuxa/dragonfly-public.git ~/dragonfly && ~/dragonfly/install.sh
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
- creates the `homelab` Docker network if it doesn't exist yet;
- creates the internal `docker-proxy` network for the socket proxy, if it doesn't exist yet;
- builds the image (several minutes and about 1 GB of memory the first time);
- starts the container and waits for it to answer;
- shares it on your tailnet with `tailscale serve`, which asks for sudo;
- checks that the inventory was read;
- prints the address, how to log in, and what's left to do.

Run it again at any time: it keeps what's set and asks only for what's missing.

| Command | What it does |
|---|---|
| `./install.sh` | set up, or repair, everything |
| `./install.sh --status` | is it running and shared, how many home lab checks, which checks failed recently, does the socket proxy answer, which settings `.env` lacks |
| `./install.sh --env` | add settings that are new in `.env.example` to `.env`, blank, and say what each is for (install and `--update` do this too) |
| `./install.sh --update` | `git pull`, rebuild and restart |
| `./install.sh --telegram` | set up or change Telegram alerts |
| `./install.sh --restart` | restart it, for example after editing your own checks |
| `./install.sh --remove` | stop and remove the container (settings are kept) |
| `--no-serve` | don't share over Tailscale (open it through `ssh -L 8882:localhost:8882 SERVER`) |

Settings live in two files, both ignored by Git:

- `.env` holds logins, alerts and optional widget tokens (`ICS_MINE`, `TODOIST_TOKEN`,
  `TMDB_TOKEN`); see `.env.example`. Run `./install.sh` after editing it.
- `deploy/homelab/.env` holds `HOMELAB_SERVICES_DIR` (default `~/homelab/services`),
  `HOMELAB_NETWORK` (default `homelab`), `DOCKER_PROXY_NETWORK` (default `docker-proxy`) and
  `DRAGONFLY_PORT` (default `8882`). Set these as
  environment variables on the first run to change them, for example
  `DRAGONFLY_PORT=8883 ./install.sh`.

If the home lab's old Gatus still holds port 8882, the installer says so. Remove it with
`~/homelab/services/install.sh --remove gatus`.

## Updating

```bash
cd ~/dragonfly && ./install.sh --update
```

This pulls the latest code (`git pull --ff-only`), then runs the newly pulled installer, which
rebuilds the image, restarts the container and checks it comes back, with no questions asked. These files are never in Git, so updating keeps
them: `.env` (logins, password hash, secrets, alert settings), `deploy/homelab/.env` (paths and
port) and your checks in `deploy/homelab/custom/`. The only thing lost is the Gatus check history,
which lives inside the container and starts fresh whenever the container is recreated.

- **New settings:** a newer version may add optional settings to `.env.example`. Compare with
  `diff .env.example .env` and copy over the ones you want, then run `./install.sh`.
- **Local edits:** if the pull refuses because you changed a tracked file, keep your edit with
  `git stash`, run `./install.sh --update`, then `git stash pop`.
- **Repository moved:** if the project moves to a new address, point your copy at it with
  `git remote set-url origin NEW-URL`, then run `./install.sh --update`.
- **Updating from a version before container control:** older installers finish an update with
  their own, old steps, which don't create the `docker-proxy` network the new `compose.yml`
  needs. Update this once with `git pull --ff-only && ./install.sh` instead. If you already ran
  `./install.sh --update` and it stopped with "network docker-proxy declared as external, but
  could not be found", run `./install.sh`. Later updates rerun the pulled installer themselves.
- **Container control:** after updating, the installer warns until the home lab runs the socket
  proxy; nothing else changes until then. Once the proxy and labels are in place ([Container
  control](#container-control)), `./install.sh --status` confirms it; no restart is needed.
- **Home lab updates:** update the home lab on its own (`git pull`, then
  `services/install.sh --update` in `~/homelab`). Dragonfly notices the rewritten
  `monitoring.json` within a minute.

## How the checks work

The installer sets `HOMELAB_INVENTORY`, which points the bridge at the inventory. At startup, and
whenever the file changes (checked every 30 seconds), the bridge writes `homelab.yml` into Gatus's
config directory, and Gatus reloads it.

- Each app with a `healthUrl` gets an HTTP check every 2 minutes, `[STATUS] == 200`.
- Each `dns` check, such as `internet`, runs every 5 minutes, `[DNS_RCODE] == NOERROR`.
- Apps without a `healthUrl` are listed as "No check". Unknown check types are logged and skipped.
- Icons come from [dashboard-icons](https://github.com/homarr-labs/dashboard-icons) by app `id`,
  with a generic icon when there's none. An optional `icon` key per service overrides it
  (`sh:diun`, `mdi:docker` or a URL).
- An inventory with a `schema` other than 1, or one that doesn't parse, is logged and rejected,
  and the previous checks stay. If the file disappears, its checks are removed.
- Home lab checks alert through `HOMELAB_ALERT_TYPE` (default `telegram`), a comma-separated list
  such as `telegram,slack`. Failure threshold 3, success threshold 2, send on resolved. Live and
  Staging alert through `GATUS_ALERT_TYPE` (default `slack`); a blank value turns them off.

The inventory folder is mounted read-only, rather than the file alone, because a replaced file
would go unseen. Dragonfly reads only `monitoring.json`, but note that the folder also holds the
home lab's `telegram.env`. The container runs as user 1000. If it can't read `monitoring.json`, the
installer makes the file readable; it holds no secrets.

## Your own checks

To add checks of your own, as the home lab's old `custom.yaml` did, put them in `*.yml` files in
`deploy/homelab/custom/`. Those files are ignored by Git, so private addresses stay out of the
repository. The container copies them into Gatus's config directory at startup, so run
`./install.sh --restart` after editing them; a restart keeps the check history. The generator only ever replaces its own files
(`providers.yml`, `runtime.yml`, `ui.yml`, `deployments.yml` and `homelab.yml`) and never touches
these. Give each check its own `group`, which appears as its own heading under Others. On any
other host, set `GATUS_CUSTOM_DIR` or mount a folder at `/app/config/gatus.d`.

```yaml
# deploy/homelab/custom/network.yml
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

Gatus history is kept inside the container and is lost when the container is recreated.

## Container control

The **Top consumers** widget on the Muxaase page lists the home lab containers you've marked as
stoppable, heaviest RAM first. Each row has RAM and CPU bars and a state, and you can stop, start
or restart the container. Stopping a container frees its RAM; neither stopping nor pausing frees
disk, so the widget also shows `docker system df` totals with a **Reclaim disk** button, which
removes unused build cache and dangling images. The buttons are plain HTML forms, with no
JavaScript.

A container stopped here is shown as **Stopped by you**. Its health check leaves Gatus's
`homelab.yml` until it runs again, so Telegram stays quiet. Starting it from the dashboard
clears the mark, and so does starting it any other way: Dragonfly looks every minute. The marks
are kept in the `state` volume, so they survive a rebuild.

How it stays safe:

- Dragonfly never mounts the Docker socket. It talks only to a socket proxy on an internal
  network, which accepts connections from `dragonfly` alone. The proxy allows container list,
  inspect and stats, `docker system df`, start, stop and restart, and the two prunes. Create,
  exec, delete and everything else are refused.
- Only containers labelled `dragonfly.control=true` are listed. Before every action, Dragonfly
  reads the container's labels from Docker again and acts on its exact name and id.
- Every button press must come from the dashboard's own address (the `Origin` header must match
  `PUBLIC_URL`) and carry a valid dashboard password session, on top of the Google login.
- On the cloud copies, and anywhere `DOCKER_PROXY_URL` is unset, the widget is hidden and the
  routes return 404.

Settings:

| Where | Setting | Meaning |
|---|---|---|
| `deploy/homelab/.env` | `DOCKER_PROXY_URL` | the socket proxy, default `http://socket-proxy:2375`; set it blank to turn control off |
| `deploy/homelab/.env` | `DOCKER_PROXY_NETWORK` | the proxy's internal network, default `docker-proxy` (the installer creates it) |
| `.env` | `BESZEL_URL`, `DOZZLE_URL` | optional: Metrics (Beszel) and Logs (Dozzle) links on each row; when blank, the `url` of the inventory's `beszel` and `dozzle` apps |

`./install.sh` and `./install.sh --status` check that the proxy answers. If it doesn't, they print
what to do and carry on; everything else works without it.

## Home lab side: what kmuxa/homelab must provide

This repository doesn't change the home lab. These are the changes it needs:

- [ ] **Limits on every long-running service.** Give each one `mem_limit` and `cpus`, so the bars
  show usage against a real limit and one app can't starve the rest.
- [ ] **Labels on the services you may stop.** Add `dragonfly.control=true` and
  `dragonfly.url=https://…` (the app's address, which the row's name links to). If a container's
  name and Compose service differ from its `id` in `monitoring.json`, also add
  `dragonfly.check=<id>` so stopping it pauses the right check. **Never** label `dragonfly`,
  `tailscale`, `socket-proxy`, or the Beszel hub or agent. Stopping any of these would cut off
  the dashboard or its metrics.
- [ ] **The socket proxy**, on an internal network only. Find the docker group's id with
  `getent group docker | cut -d: -f3`. Create the network with
  `docker network create --internal docker-proxy` if it doesn't exist yet, then add:

  ```yaml
  services:
    socket-proxy:
      image: wollomatic/socket-proxy:1
      container_name: socket-proxy
      restart: unless-stopped
      user: "65534:${DOCKER_GID}"   # nobody, in the docker group
      read_only: true
      mem_limit: 64m
      cpus: 0.25
      cap_drop: [ALL]
      security_opt: [no-new-privileges]
      command:
        - '-loglevel=info'
        - '-listenip=0.0.0.0'
        - '-allowfrom=dragonfly'
        - '-allowGET=(/_ping|/v1\.[0-9]+/(containers/json|containers/[a-zA-Z0-9][a-zA-Z0-9_.-]*/(json|stats)|system/df))'
        - '-allowPOST=/v1\.[0-9]+/(containers/[a-zA-Z0-9][a-zA-Z0-9_.-]*/(start|stop|restart)|images/prune|build/prune)'
        - '-watchdoginterval=3600'
        - '-stoponwatchdog'
        - '-shutdowngracetime=5'
      volumes:
        - /var/run/docker.sock:/var/run/docker.sock:ro
      networks: [docker-proxy]

  networks:
    docker-proxy:
      external: true   # created with --internal: no route out, no published port
  ```

  The proxy adds `^` and `$` to each rule and matches the path alone, so these two rules are the
  whole allowlist. Dragonfly's tests check the client against these exact lines.
- [ ] **Dozzle behind the login.** Remove `DOZZLE_ENABLE_ACTIONS`, because starting and stopping
  belongs to Dragonfly, and remove Dozzle's published port. Put Dozzle behind oauth2-proxy with
  `DOZZLE_AUTH_PROVIDER=forward-proxy`, `DOZZLE_AUTH_HEADER_USER=X-Forwarded-User`,
  `DOZZLE_AUTH_HEADER_EMAIL=X-Forwarded-Email` and
  `DOZZLE_AUTH_HEADER_NAME=X-Forwarded-Preferred-Username`.
- [ ] **Beszel with Google login.** In PocketBase, enable Google OAuth on the `users` collection,
  with the redirect URL `<beszel-url>/api/oauth2-redirect`. Once Google login works, set
  `DISABLE_PASSWORD_AUTH=true`.
- [ ] **Later:** protect the host from load that doesn't run in a container, such as development
  builds, with zram and earlyoom.
