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
- builds the image (several minutes and about 1 GB of memory the first time);
- starts the container and waits for it to answer;
- shares it on your tailnet with `tailscale serve`, which asks for sudo;
- checks that the inventory was read;
- prints the address, how to log in, and what's left to do.

Run it again at any time: it keeps what's set and asks only for what's missing.

| Command | What it does |
|---|---|
| `./install.sh` | set up, or repair, everything |
| `./install.sh --status` | is it running and shared, how many home lab checks, which checks failed recently |
| `./install.sh --update` | `git pull`, rebuild and restart |
| `./install.sh --telegram` | set up or change Telegram alerts |
| `./install.sh --restart` | restart it, for example after editing your own checks |
| `./install.sh --remove` | stop and remove the container (settings are kept) |
| `--no-serve` | don't share over Tailscale (open it through `ssh -L 8882:localhost:8882 SERVER`) |

Settings live in two files, both ignored by Git:

- `.env` holds logins, alerts and optional widget tokens (`ICS_MINE`, `TODOIST_TOKEN`,
  `TMDB_TOKEN`); see `.env.example`. Run `./install.sh` after editing it.
- `deploy/homelab/.env` holds `HOMELAB_SERVICES_DIR` (default `~/homelab/services`),
  `HOMELAB_NETWORK` (default `homelab`) and `DRAGONFLY_PORT` (default `8882`). Set these as
  environment variables on the first run to change them, for example
  `DRAGONFLY_PORT=8883 ./install.sh`.

If the home lab's old Gatus still holds port 8882, the installer says so. Remove it with
`~/homelab/services/install.sh --remove gatus`.

## Updating

```bash
cd ~/dragonfly && ./install.sh --update
```

This pulls the latest code (`git pull --ff-only`), rebuilds the image, restarts the container and
checks it comes back, with no questions asked. These files are never in Git, so updating keeps
them: `.env` (logins, password hash, secrets, alert settings), `deploy/homelab/.env` (paths and
port) and your checks in `deploy/homelab/custom/`. The only thing lost is the Gatus check history,
which lives inside the container and starts fresh whenever the container is recreated.

- **New settings:** a newer version may add optional settings to `.env.example`. Compare with
  `diff .env.example .env` and copy over the ones you want, then run `./install.sh`.
- **Local edits:** if the pull refuses because you changed a tracked file, keep your edit with
  `git stash`, run `./install.sh --update`, then `git stash pop`.
- **Repository moved:** if the project moves to a new address, point your copy at it with
  `git remote set-url origin NEW-URL`, then run `./install.sh --update`.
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
