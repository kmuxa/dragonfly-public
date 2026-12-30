#!/usr/bin/env bash
# Install Dragonfly on this server, or repair it. Safe to run again.
#   ./install.sh              set up everything, asking only for what's missing
#   ./install.sh --update     pull the latest code, rebuild and restart
#   ./install.sh --telegram   set up or change Telegram alerts
#   ./install.sh --files      set up Dragonfly Files: phone backup and every cloud account in one place
#   ./install.sh --files-phone   make the rclone.conf and script for your Android phone
#   ./install.sh --files-off  turn Dragonfly Files off (its settings and your files are kept)
#   ./install.sh --status     is it running, and what is it checking?
#   ./install.sh --version    which version is running, and which one is checked out
#   ./install.sh --env        add settings new in .env.example to .env (works anywhere)
#   ./install.sh --restart    restart it, e.g. after editing deploy/server/custom/
#   ./install.sh --remove     stop and remove the container (settings are kept)
# Add --no-serve to skip sharing it over Tailscale.
# Settings: .env (logins, alerts) and deploy/server/.env (paths, network, port).
# Commands that don't need the terminal read /dev/null, so they can't swallow typed answers.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY="$DIR/deploy/server"
ENV_FILE="$DIR/.env"
COMPOSE_ENV="$DEPLOY/.env"
IMAGE=dragonfly:server
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
FACTS_UNIT=dragonfly-facts
CONTROL_UNIT=dragonfly-control
SERVE=1
DNS_NAME=""
READY_TIMEOUT=${READY_TIMEOUT:-180} # seconds to wait after starting
MIN_COMPOSE=2.30.0                  # for env_file "format: raw"

if [[ -t 1 && -z ${NO_COLOR:-} ]]; then
  C_OK=$'\e[32m' C_WARN=$'\e[33m' C_FAIL=$'\e[31m' C_BOLD=$'\e[1m' C_DIM=$'\e[2m' C_OFF=$'\e[0m'
else
  C_OK="" C_WARN="" C_FAIL="" C_BOLD="" C_DIM="" C_OFF=""
fi
die() { printf '%sError:%s %s\n' "$C_FAIL" "$C_OFF" "$*" >&2; exit 1; }
say() { printf '\n%s== %s ==%s\n' "$C_BOLD" "$*" "$C_OFF"; }
step() { printf '  %s…%s %s\n' "$C_DIM" "$C_OFF" "$*"; }
ok() { printf '  %s✓%s %s\n' "$C_OK" "$C_OFF" "$*"; }
warn() { printf '  %s!%s %s\n' "$C_WARN" "$C_OFF" "$*"; }
bad() { printf '  %s✗%s %s\n' "$C_FAIL" "$C_OFF" "$*"; }

# KEY=value files. Values are taken literally (Compose reads .env with format: raw).
env_get() { # file key
  [[ -f $1 ]] || return 0
  sed -n "s/^$2=//p" "$1" | tail -n 1
}
env_has() { [[ -f $1 ]] && grep -q "^$2=" "$1"; }
env_put() { # file key value: replace the line in place, or append it
  local file=$1 tmp
  [[ -f $file ]] || (umask 077 && : >"$file")
  tmp=$(mktemp "$file.XXXXXX")
  K=$2 V=$3 awk 'index($0, ENVIRON["K"] "=") == 1 { if (!done) print ENVIRON["K"] "=" ENVIRON["V"]; done = 1; next }
    { print } END { if (!done) print ENVIRON["K"] "=" ENVIRON["V"] }' "$file" >"$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$file"
}

# Settings .env.example has that a .env lacks, one "KEY<tab>what it is" per line.
# The explanation is the comment just above the key (or its group) in .env.example;
# commented-out keys are optional overrides and are left out.
missing_settings() { # env file
  [[ -f $DIR/.env.example ]] || return 0
  awk -v envfile="$1" '
    BEGIN { while ((getline l < envfile) > 0) if (match(l, /^[A-Za-z_][A-Za-z0-9_]*=/)) have[substr(l, 1, RLENGTH - 1)] = 1 }
    /^$/ || /^# *[A-Za-z_][A-Za-z0-9_]*=/ { hint = ""; incomment = 0; next }
    /^#/ { t = $0; sub(/^# */, "", t); hint = incomment ? hint " " t : t; incomment = 1; next }
    match($0, /^[A-Za-z_][A-Za-z0-9_]*=/) {
      incomment = 0
      k = substr($0, 1, RLENGTH - 1)
      if (!(k in have)) print k "\t" (hint == "" ? "optional; see .env.example" : hint)
    }' "$DIR/.env.example"
}
show_missing() { # lines from missing_settings
  local key hint
  while IFS=$'\t' read -r key hint; do
    ((${#hint} <= 110)) || hint="${hint:0:107}..."
    printf '      %s%s%s  %s\n' "$C_BOLD" "$key" "$C_OFF" "$hint"
  done <<<"$1"
}
# Add what's missing, blank (the same as a new .env), and say what each is for.
add_missing_settings() {
  local missing key
  missing=$(missing_settings "$ENV_FILE")
  [[ -n $missing ]] || return 0
  while IFS=$'\t' read -r key _; do env_put "$ENV_FILE" "$key" ""; done <<<"$missing"
  warn "new settings added to $ENV_FILE, blank (fill in the ones you want, then run ./install.sh):"
  show_missing "$missing"
}
# ./install.sh --env: also works off the server, e.g. for a local .env.
env_command() {
  say "Settings"
  if [[ ! -f $ENV_FILE ]]; then
    cp "$DIR/.env.example" "$ENV_FILE"
    chmod 600 "$ENV_FILE"
    ok "created $ENV_FILE from .env.example; fill in the Google login settings"
    return 0
  fi
  if [[ -z $(missing_settings "$ENV_FILE") ]]; then
    ok "$ENV_FILE has every setting in .env.example"
    return 0
  fi
  add_missing_settings
  step "blank means off or the default; restart Dragonfly after filling any in"
}

compose() { docker compose --project-directory "$DEPLOY" -f "$DEPLOY/compose.yml" "$@"; }
compose_up() { docker compose --progress quiet --project-directory "$DEPLOY" -f "$DEPLOY/compose.yml" up -d --remove-orphans </dev/null; }
running() { [[ -n $(compose ps -q --status running 2>/dev/null) ]]; }
url() { if ((SERVE)); then echo "https://$DNS_NAME:$PORT"; else echo "http://localhost:$PORT"; fi; }

tailscale_up() {
  command -v tailscale >/dev/null && grep -q '"BackendState": *"Running"' <<<"$(tailscale status --json 2>/dev/null)"
}

# Paths and port live in deploy/server/.env, so a plain "docker compose" works
# later too, even under sudo (where $HOME would point at /root).
load_settings() {
  move_old_deploy
  PORT=${DRAGONFLY_PORT:-$(env_get "$COMPOSE_ENV" DRAGONFLY_PORT)}
  PORT=${PORT:-8882}
  SERVICES_DIR=${SERVICES_DIR:-$(env_get "$COMPOSE_ENV" SERVICES_DIR)}
  SERVICES_DIR=${SERVICES_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/services.d}
  FACTS_DIR=${FACTS_DIR:-$(env_get "$COMPOSE_ENV" FACTS_DIR)}
  FACTS_DIR=${FACTS_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/dragonfly}
  NETWORK=${MONITOR_NETWORK:-$(env_get "$COMPOSE_ENV" MONITOR_NETWORK)}
  SERVER=${SERVER_NAME:-$(env_get "$COMPOSE_ENV" SERVER_NAME)}
  SERVER=${SERVER:-$(hostname -s 2>/dev/null || hostname)}
  PROXY_NETWORK=${DOCKER_PROXY_NETWORK:-$(env_get "$COMPOSE_ENV" DOCKER_PROXY_NETWORK)}
  PROXY_NETWORK=${PROXY_NETWORK:-docker-proxy}
  LOGS_NETWORK=${LOGS_NETWORK:-$(env_get "$COMPOSE_ENV" LOGS_NETWORK)}
  LOGS_NETWORK=${LOGS_NETWORK:-dragonfly-logs}
  [[ $PORT =~ ^[0-9]+$ ]] || die "DRAGONFLY_PORT must be a number"
}

preflight() {
  [[ $(uname -s) == Linux ]] || die "run this on the server, for example: ssh -t SERVER '~/apps/dragonfly/install.sh'"
  ((EUID != 0)) || die "run this as your normal user, not with sudo (it asks for sudo when it needs it)"
  command -v docker >/dev/null || die "Docker is not installed: see https://docs.docker.com/engine/install/"
  docker info >/dev/null 2>&1 || die "can't reach Docker. Are you in the docker group? If you were just added, log out and back in."
  local v
  v=$(docker compose version --short 2>/dev/null) || die "the Docker Compose plugin is missing: install docker-compose-plugin with your package manager (https://docs.docker.com/compose/install/linux/)"
  v=${v#v}
  [[ $(printf '%s\n%s\n' "$MIN_COMPOSE" "$v" | sort -V | head -n 1) == "$MIN_COMPOSE" ]] ||
    die "Docker Compose $v is too old; $MIN_COMPOSE or newer is needed. Install Docker from Docker's repository: https://docs.docker.com/engine/install/"
  command -v curl >/dev/null || die "curl is missing: install it with your package manager"
  command -v openssl >/dev/null || die "openssl is missing: install it with your package manager"
  if ((SERVE)) && tailscale_up; then
    DNS_NAME=$(tailscale status --json | sed -n 's/.*"DNSName": *"\([^"]*\)\.".*/\1/p' | sed -n 1p)
  fi
  [[ -n $DNS_NAME ]] || SERVE=0
}

ask() { # prompt [default]: prints the answer
  local answer
  read -rp "  $1${2:+ [$2]}: " answer
  printf '%s' "${answer:-${2:-}}"
}
ask_secret() { # prompt
  local answer
  read -rsp "  $1 (hidden): " answer
  echo >&2
  printf '%s' "$answer"
}
need_terminal() { [[ -t 0 ]] || die "$1 is not set in $ENV_FILE; run ./install.sh from a terminal (ssh -t) to be asked for it"; }

configure_login() {
  say "Settings"
  if [[ ! -f $ENV_FILE ]]; then
    cp "$DIR/.env.example" "$ENV_FILE"
    ok "created $ENV_FILE from .env.example"
  fi
  chmod 600 "$ENV_FILE"
  add_missing_settings

  env_put "$ENV_FILE" PUBLIC_URL "$(url)"
  if ((SERVE)); then
    env_put "$ENV_FILE" OAUTH2_PROXY_COOKIE_SECURE true
    ok "address: $(url) (your Tailscale devices only)"
  else
    env_put "$ENV_FILE" OAUTH2_PROXY_COOKIE_SECURE false
    warn "Tailscale is not running: Dragonfly listens on this server only, at $(url)"
    warn "from your computer: ssh -L $PORT:localhost:$PORT SERVER, then open $(url)"
  fi

  if [[ -z $(env_get "$ENV_FILE" OAUTH2_PROXY_CLIENT_ID) || -z $(env_get "$ENV_FILE" OAUTH2_PROXY_CLIENT_SECRET) ]]; then
    need_terminal OAUTH2_PROXY_CLIENT_ID
    cat <<MSG

  ${C_BOLD}Google login${C_OFF}: only the Google accounts you list can open Dragonfly.
    1. Open https://console.cloud.google.com/apis/credentials (any project).
    2. If asked, set up the OAuth consent screen: External, add yourself as a test user.
    3. Create credentials > OAuth client ID > Web application.
    4. Under "Authorized redirect URIs" add:  $(url)/oauth2/callback
    5. Copy the client ID and client secret below.
MSG
    local id secret
    id=$(ask "Client ID")
    [[ $id == *.apps.googleusercontent.com ]] || die "that doesn't look like a Google client ID (it ends in .apps.googleusercontent.com)"
    secret=$(ask_secret "Client secret")
    [[ -n $secret ]] || die "the client secret is needed"
    env_put "$ENV_FILE" OAUTH2_PROXY_CLIENT_ID "$id"
    env_put "$ENV_FILE" OAUTH2_PROXY_CLIENT_SECRET "$secret"
    ok "Google login saved"
  fi

  local emails
  emails=$(env_get "$ENV_FILE" ALLOWED_EMAILS)
  if [[ -z $emails || $emails == you@gmail.com ]]; then
    need_terminal ALLOWED_EMAILS
    emails=$(ask "Google accounts allowed in (comma-separated)")
    [[ $emails == *@* ]] || die "at least one email address is needed"
    env_put "$ENV_FILE" ALLOWED_EMAILS "$emails"
  fi
  ok "allowed in: $(env_get "$ENV_FILE" ALLOWED_EMAILS)"

  if [[ -z $(env_get "$ENV_FILE" OAUTH2_PROXY_COOKIE_SECRET) ]]; then
    env_put "$ENV_FILE" OAUTH2_PROXY_COOKIE_SECRET "$(openssl rand -base64 32 | tr -- '+/' '-_')"
    ok "generated the login cookie secret"
  fi
  if [[ -z $(env_get "$ENV_FILE" GLANCE_SECRET_KEY) ]]; then
    env_put "$ENV_FILE" GLANCE_SECRET_KEY "$(openssl rand -base64 64 | tr -d '\n')"
    ok "generated the dashboard secret key"
  fi
  [[ -n $(env_get "$ENV_FILE" GLANCE_USER) ]] || env_put "$ENV_FILE" GLANCE_USER dragonfly

  # This copy also checks Live and Staging. If a cloud copy already alerts on
  # those, a second set of Slack alerts would only repeat them.
  if ! env_has "$ENV_FILE" GATUS_ALERT_TYPE; then
    local answer=y
    if [[ -t 0 ]]; then
      echo
      echo "  Dragonfly checks your Live and Staging sites here as well as in the cloud copies."
      answer=$(ask "Do cloud copies (Render, Modal, Koyeb) already send their Slack alerts? y/n" y)
    fi
    if [[ $answer == [nN]* ]]; then
      env_put "$ENV_FILE" GATUS_ALERT_TYPE slack
      ok "Live and Staging alerts: Slack (set GATUS_SLACK_WEBHOOK_URL in .env)"
    else
      env_put "$ENV_FILE" GATUS_ALERT_TYPE ""
      ok "Live and Staging alerts: off here, so they aren't sent twice"
    fi
  fi
}

# The dashboard password, the second lock after Google. Hashed with Glance
# itself, so it needs the image.
configure_password() {
  [[ -z $(env_get "$ENV_FILE" GLANCE_PASSWORD_HASH) ]] || return 0
  need_terminal GLANCE_PASSWORD_HASH
  say "Dashboard password"
  echo "  After Google, Dragonfly asks for a user name and password of its own."
  echo "  User name: $(env_get "$ENV_FILE" GLANCE_USER)"
  local pw again hash
  while :; do
    pw=$(ask_secret "New password (at least 8 characters)")
    ((${#pw} >= 8)) || { warn "too short"; continue; }
    again=$(ask_secret "Same password again")
    [[ $pw == "$again" ]] && break
    warn "they didn't match; try again"
  done
  # The password goes in through the environment, not the docker command line.
  hash=$(P=$pw docker run --rm -e P --entrypoint /bin/sh "$IMAGE" -c '/app/glance password:hash "$P"' 2>/dev/null | tail -n 1)
  [[ $hash == \$2* ]] || die "couldn't hash the password"
  env_put "$ENV_FILE" GLANCE_PASSWORD_HASH "$hash"
  ok "password saved (only its hash is stored)"
}

# Call the Telegram API. The token goes through stdin so it is not in "ps".
telegram_api() { # token method [curl args...]
  local token=$1 method=$2
  shift 2
  printf 'url = "%s/bot%s/%s"\n' "${TELEGRAM_API_URL:-https://api.telegram.org}" "$token" "$method" | curl -sS -m 20 -K - "$@"
}

# Telegram's own explanation ("Unauthorized"), or curl's (no network, DNS).
telegram_reason() {
  local why
  why=$(sed -n 's/.*"description":"\([^"]*\)".*/\1/p' <<<"$1")
  [[ -n $why ]] || why=$(head -n 1 <<<"$1")
  printf '%s' "${why:-no answer from api.telegram.org}" | cut -c1-160
}

# This server's checks alert through Telegram, using a bot of your own.
telegram_setup() { # force
  local force=${1:-0} token="" chat="" reply
  if ((!force)) && [[ -n $(env_get "$ENV_FILE" TELEGRAM_BOT_TOKEN) ]]; then
    ok "Telegram alerts already set up (change them with ./install.sh --telegram)"
    return 0
  fi
  [[ -t 0 ]] || { warn "Telegram alerts not set up; run ./install.sh --telegram from a terminal"; return 0; }
  say "Telegram alerts (optional)"
  echo "  In Telegram, message @BotFather, send /newbot and copy the token it gives you."
  echo "  (An existing bot's token works too. Press Enter to skip; run ./install.sh --telegram later.)"
  token=$(ask_secret "Bot token")
  token=${token//[[:space:]]/} # pasted tokens often carry a space or line ending
  [[ -n $token ]] || { step "skipped"; return 0; }
  [[ $token =~ ^[0-9]+:[A-Za-z0-9_-]+$ ]] || { warn "that doesn't look like a bot token (digits:letters); skipped"; return 0; }
  reply=$(telegram_api "$token" getMe 2>&1) || true
  if [[ $reply != *'"ok":true'* ]]; then
    warn "Telegram didn't accept the token: $(telegram_reason "$reply")"
    warn "skipped; check the token with @BotFather (/mybots), then run ./install.sh --telegram"
    return 0
  fi
  # Dragonfly Files' Telegram inbox reads the bot's messages too; pause it meanwhile.
  compose stop files-sync </dev/null >/dev/null 2>&1 || true
  read -rp "  Now send your bot any message (in a group: add the bot, send /start), then press Enter. " _ || return 0
  reply=$(telegram_api "$token" getUpdates) || reply=""
  chat=$(grep -o '"chat":{"id":-\{0,1\}[0-9]*' <<<"$reply" | tail -n 1 | grep -o -- '-\{0,1\}[0-9]*$') || true
  [[ -n $chat ]] || { warn "no message found; run ./install.sh --telegram to try again"; return 0; }
  reply=$(telegram_api "$token" sendMessage --data-urlencode "chat_id=$chat" \
    --data-urlencode "text=$(hostname): Dragonfly alerts are connected" 2>&1) || true
  [[ $reply == *'"ok":true'* ]] || { warn "the test message failed: $(telegram_reason "$reply"); skipped"; return 0; }
  env_put "$ENV_FILE" TELEGRAM_BOT_TOKEN "$token"
  env_put "$ENV_FILE" TELEGRAM_CHAT_ID "$chat"
  ok "test message sent; check Telegram"
}

# Versions before deploy/server/ kept their settings in another folder: carry
# the port and your own checks over once, and stop the old Compose project.
move_old_deploy() {
  local old="${DIR:?}/deploy/homelab" f port
  [[ -d $old ]] || return 0
  port=$(env_get "$old/.env" DRAGONFLY_PORT)
  [[ -z $port ]] || env_has "$COMPOSE_ENV" DRAGONFLY_PORT || env_put "$COMPOSE_ENV" DRAGONFLY_PORT "$port"
  mkdir -p "$DEPLOY/custom"
  for f in "$old"/custom/*.yml; do
    [[ -f $f && ! -e $DEPLOY/custom/${f##*/} ]] && mv "$f" "$DEPLOY/custom/"
  done
  if [[ $(uname -s) == Linux ]] && command -v docker >/dev/null &&
    [[ -n $(docker ps -aq --filter label=com.docker.compose.project=dragonfly-homelab 2>/dev/null) ]]; then
    docker compose -p dragonfly-homelab down </dev/null >/dev/null 2>&1 || true
    ok "stopped the previous Dragonfly containers (port and your checks carried over)"
  fi
  rm -rf "${DIR:?}/deploy/homelab"
}

# The network most manifests name, so Gatus can reach their health URLs by
# container name.
manifest_networks() {
  { grep -ho '"network": *"[^"]*"' "$SERVICES_DIR"/*.json 2>/dev/null || true; } | sed 's/.*"\([^"]*\)"$/\1/'
}

# What Dragonfly watches here: every container (through its socket proxy),
# and the service manifests that installers drop into SERVICES_DIR.
# Dozzle's address on LOGS_NETWORK, if it is there: http://SERVICE:8080, its
# Compose service name (or container name) and Dozzle's default port.
logs_upstream() {
  local id
  for id in $(docker network inspect -f '{{range $id, $c := .Containers}}{{$id}} {{end}}' "$LOGS_NETWORK" 2>/dev/null); do
    docker inspect -f '{{.Config.Image}} {{with index .Config.Labels "com.docker.compose.service"}}{{.}}{{else}}-{{end}} {{.Name}}' "$id" 2>/dev/null
  done | awk '$1 ~ /dozzle/ { name = ($2 != "-" ? $2 : substr($3, 2)); print "http://" name ":8080"; exit }'
}

configure_server() {
  say "This server"
  local count others
  mkdir -p "$SERVICES_DIR" "$FACTS_DIR" "$FACTS_DIR/requests"
  chmod 755 "$SERVICES_DIR" "$FACTS_DIR"
  # Start/Stop/Restart requests for native services. Dragonfly writes here as a
  # member of your group (CONTROL_GID); nobody else can.
  chgrp "$(id -g)" "$FACTS_DIR/requests"
  chmod 2770 "$FACTS_DIR/requests"
  count=$(find "$SERVICES_DIR" -maxdepth 1 -name '*.json' | wc -l | tr -d ' ')
  ok "service manifests: $count in $SERVICES_DIR (new ones are picked up within a minute)"
  [[ -n $NETWORK ]] || NETWORK=$(manifest_networks | sort | uniq -c | sort -rn | awk 'NR == 1 { print $2 }')
  NETWORK=${NETWORK:-services}
  others=$(manifest_networks | sort -u | { grep -vxF -e "$NETWORK" -e "$LOGS_NETWORK" || true; } | tr '\n' ' ')
  [[ -z ${others// /} ]] ||
    warn "some manifests name other Docker networks (${others% }); their health checks only work on \"$NETWORK\""
  if ! docker network inspect "$NETWORK" >/dev/null 2>&1; then
    docker network create "$NETWORK" >/dev/null
    ok "created the shared Docker network \"$NETWORK\""
  else
    ok "joining the Docker network \"$NETWORK\""
  fi
  # Container control reaches Dragonfly's socket proxy over this network only.
  # Internal: no route out, so nothing else can use it to reach Docker.
  if ! docker network inspect "$PROXY_NETWORK" >/dev/null 2>&1; then
    docker network create --internal "$PROXY_NETWORK" >/dev/null
    ok "created the internal Docker network \"$PROXY_NETWORK\" for the socket proxy"
  elif [[ $(docker network inspect -f '{{.Internal}}' "$PROXY_NETWORK") != true ]]; then
    warn "the Docker network \"$PROXY_NETWORK\" is not internal; recreate it with: docker network create --internal $PROXY_NETWORK"
  fi
  # Dozzle (logs) joins this one to sit behind Dragonfly's Google login at
  # /logs/. It believes the login headers Dragonfly sends, so the network is
  # internal and nothing but Dragonfly and Dozzle may be on it.
  if ! docker network inspect "$LOGS_NETWORK" >/dev/null 2>&1; then
    docker network create --internal "$LOGS_NETWORK" >/dev/null
    ok "created the internal Docker network \"$LOGS_NETWORK\" for Dozzle"
  elif [[ $(docker network inspect -f '{{.Internal}}' "$LOGS_NETWORK") != true ]]; then
    warn "the Docker network \"$LOGS_NETWORK\" is not internal; recreate it with: docker network create --internal $LOGS_NETWORK"
  fi
  # LOGS_UPSTREAM set by hand wins (another name or port); otherwise find Dozzle.
  local logs
  logs=$(env_get "$COMPOSE_ENV" LOGS_UPSTREAM)
  [[ -n $logs ]] || logs=$(logs_upstream)
  if [[ -n $logs ]]; then
    env_put "$COMPOSE_ENV" LOGS_UPSTREAM "$logs"
    ok "Logs: Dozzle ($logs) at $(env_get "$ENV_FILE" PUBLIC_URL)/logs/, behind Google login"
  fi
  env_put "$COMPOSE_ENV" SERVER_NAME "$SERVER"
  env_put "$COMPOSE_ENV" SERVICES_DIR "$SERVICES_DIR"
  env_put "$COMPOSE_ENV" FACTS_DIR "$FACTS_DIR"
  env_put "$COMPOSE_ENV" CONTROL_GID "$(id -g)"
  env_put "$COMPOSE_ENV" MONITOR_NETWORK "$NETWORK"
  env_put "$COMPOSE_ENV" DOCKER_PROXY_NETWORK "$PROXY_NETWORK"
  env_put "$COMPOSE_ENV" LOGS_NETWORK "$LOGS_NETWORK"
  env_put "$COMPOSE_ENV" DRAGONFLY_PORT "$PORT"
}

# Native services (systemd units, services on 127.0.0.1) are out of the
# container's sight. A user timer checks the ones the manifests name, every
# minute, and writes the answers to FACTS_DIR/facts.json for Dragonfly.
configure_facts() {
  command -v python3 >/dev/null || { warn "python3 is missing, so native services can't be checked: install it with your package manager"; return 0; }
  systemctl --user show-environment >/dev/null 2>&1 || { warn "no systemd user session, so native services can't be checked"; return 0; }
  mkdir -p "$UNIT_DIR"
  cat >"$UNIT_DIR/$FACTS_UNIT.service" <<UNIT
[Unit]
Description=Check the native services named in service manifests, for Dragonfly

[Service]
Type=oneshot
Environment=SERVICES_DIR=$SERVICES_DIR
Environment=FACTS_FILE=$FACTS_DIR/facts.json
ExecStart=/usr/bin/env python3 $DEPLOY/facts.py
Nice=10
UNIT
  cat >"$UNIT_DIR/$FACTS_UNIT.timer" <<UNIT
[Unit]
Description=Check native services for Dragonfly every minute

[Timer]
OnBootSec=30s
OnUnitActiveSec=60s
AccuracySec=5s

[Install]
WantedBy=timers.target
UNIT
  systemctl --user daemon-reload
  systemctl --user enable --now "$FACTS_UNIT.timer" >/dev/null 2>&1 || { warn "couldn't start $FACTS_UNIT.timer"; return 0; }
  systemctl --user start "$FACTS_UNIT.service" >/dev/null 2>&1 || warn "the first host check failed: journalctl --user -u $FACTS_UNIT"
  # Without lingering, user timers stop when you log out.
  if [[ $(loginctl show-user "$USER" -p Linger --value 2>/dev/null) != yes ]]; then
    step "letting your user timers run while you're logged out (needs sudo)"
    sudo loginctl enable-linger "$USER" || warn "run: sudo loginctl enable-linger $USER"
  fi
  ok "native services: checked every minute by $FACTS_UNIT.timer"
  configure_native_control
}

# Start, Stop and Restart for native services: Dragonfly drops a request into
# FACTS_DIR/requests, and this path unit runs control.py on it, which acts
# only on the unit a manifest names.
configure_native_control() {
  cat >"$UNIT_DIR/$CONTROL_UNIT.service" <<UNIT
[Unit]
Description=Start, stop or restart a native service for Dragonfly

[Service]
Type=oneshot
Environment=SERVICES_DIR=$SERVICES_DIR
Environment=FACTS_FILE=$FACTS_DIR/facts.json
Environment=REQUESTS_DIR=$FACTS_DIR/requests
Environment=RESULTS_FILE=$FACTS_DIR/control.json
ExecStart=/usr/bin/env python3 $DEPLOY/control.py
UNIT
  cat >"$UNIT_DIR/$CONTROL_UNIT.path" <<UNIT
[Unit]
Description=Watch for Dragonfly's native service requests

[Path]
PathChanged=$FACTS_DIR/requests

[Install]
WantedBy=paths.target
UNIT
  systemctl --user daemon-reload
  if systemctl --user enable --now "$CONTROL_UNIT.path" >/dev/null 2>&1; then
    ok "native services: Start, Stop and Restart through $CONTROL_UNIT.path"
  else
    warn "couldn't start $CONTROL_UNIT.path, so native services have no buttons"
  fi
}

remove_facts() {
  systemctl --user disable --now "$FACTS_UNIT.timer" "$CONTROL_UNIT.path" >/dev/null 2>&1 || true
  rm -f "${UNIT_DIR:?}/${FACTS_UNIT:?}.service" "${UNIT_DIR:?}/${FACTS_UNIT:?}.timer" \
    "${UNIT_DIR:?}/${CONTROL_UNIT:?}.service" "${UNIT_DIR:?}/${CONTROL_UNIT:?}.path"
  systemctl --user daemon-reload >/dev/null 2>&1 || true
}

# What Tailscale forwards its HTTPS port $1 to; empty if it doesn't share it.
served_target() {
  tailscale serve status 2>/dev/null | awk -v p=":$1" '
    /^https?:\/\// { on = substr($1, length($1) - length(p) + 1) == p }
    on && $3 == "proxy" { sub(/\/$/, "", $4); print $4; exit }'
}

check_port() {
  local owner target
  owner=$(docker ps --filter "publish=$PORT" --format '{{.Label "com.docker.compose.project"}}' | sed -n 1p)
  [[ $owner != dragonfly ]] || return 0
  # Docker binds 127.0.0.1:$PORT, so only listeners on loopback or on every
  # address clash. Tailscale's sharing listens on the tailnet addresses and
  # stays while the container is stopped; it is checked on its own below.
  if [[ -n $owner ]] || awk '$4 ~ /^(127\.|0\.0\.0\.0[%:]|\*[%:]|\[::\][%:]|\[::ffff:(127\.|0\.0\.0\.0\]))/ { f = 1 }
      END { exit !f }' <<<"$(ss -ltnH "sport = :$PORT" 2>/dev/null)"; then
    die "port $PORT is already in use${owner:+ by $owner}. Pick another: DRAGONFLY_PORT=8883 ./install.sh"
  fi
  # Sharing this port for Dragonfly is ours; sharing it for anything else would
  # be replaced when Dragonfly is shared, so stop instead.
  ((SERVE)) || return 0
  target=$(served_target "$PORT")
  case $target in
    "" | "http://127.0.0.1:$PORT" | "http://localhost:$PORT") ;;
    *) die "Tailscale already shares port $PORT for $target. Pick another: DRAGONFLY_PORT=8883 ./install.sh" ;;
  esac
}

# COMPOSE_PROFILES in deploy/server/.env: "control" (the socket proxy) and
# "files" (Dragonfly Files), each on or off.
set_profile() { # name on|off
  local list
  list=$(env_get "$COMPOSE_ENV" COMPOSE_PROFILES | tr ',' '\n' | { grep -vx -e "$1" -e '' || true; } | paste -sd, -)
  [[ $2 == on ]] && list=${list:+$list,}$1
  env_put "$COMPOSE_ENV" COMPOSE_PROFILES "$list"
}

# Container control runs Dragonfly's own socket proxy (compose profile
# "control"), in the group that owns the Docker socket.
configure_control() {
  if env_has "$COMPOSE_ENV" DOCKER_PROXY_URL && [[ -z $(env_get "$COMPOSE_ENV" DOCKER_PROXY_URL) ]]; then
    set_profile control off
    compose --profile control rm -sf socket-proxy </dev/null >/dev/null 2>&1 || true
    step "container control is off (DOCKER_PROXY_URL is blank in $COMPOSE_ENV)"
    return 0
  fi
  local gid
  gid=$(stat -c %g /var/run/docker.sock 2>/dev/null) || gid=""
  if [[ ! $gid =~ ^[0-9]+$ ]]; then
    set_profile control off
    warn "can't read /var/run/docker.sock's group, so container control can't start"
    return 0
  fi
  env_put "$COMPOSE_ENV" DOCKER_GID "$gid"
  set_profile control on
  ok "container control: every container is tracked, through Dragonfly's own socket proxy"
}

# ── Dragonfly Files (opt in) ───────────────────────────────────────
# Phone backup and every cloud account in one place: rclone (files-sync) and
# the OpenList file browser (files-browser), compose profile "files". Your
# accounts are in FILES_CONFIG_DIR/rclone.conf, the groups in files.json.
# See docs/files.md.
RCLONE_IMAGE=rclone/rclone:1.76.1
FILES_MANIFEST=dragonfly-files.json

files_dir() {
  local d
  d=$(env_get "$COMPOSE_ENV" FILES_CONFIG_DIR)
  printf '%s' "${d:-${XDG_CONFIG_HOME:-$HOME/.config}/dragonfly/files}"
}
files_on() { [[ $(env_get "$COMPOSE_ENV" FILES_ENABLED) == 1 ]]; }

# rclone as you, on your rclone.conf; interactive when the terminal is.
# It shares the server's network, so a browser sign-in (rclone listens on
# 127.0.0.1:53682 meanwhile) can be reached through an SSH tunnel.
rclone_run() {
  local tty=()
  [[ -t 0 ]] && tty=(-it)
  docker run --rm "${tty[@]}" --network host --user "$(id -u):$(id -g)" -e HOME=/tmp -e RCLONE_CONFIG=/config/rclone.conf \
    -e RCLONE_MEGA_2FA -v "$(files_dir):/config" "$RCLONE_IMAGE" "$@"
}
files_remotes() { rclone_run listremotes </dev/null 2>/dev/null | tr -d '\r' | sed 's/:$//'; }

# A JSON list from space-separated remote names that rclone knows.
json_names() { # "names" "known names, one per line"
  local out="" n
  for n in $1; do
    grep -qxF -- "$n" <<<"$2" || { warn "\"$n\" isn't one of your rclone remotes; left out"; continue; }
    out+="${out:+, }\"$n\""
  done
  printf '[%s]' "$out"
}

# One option of a remote, from rclone.conf.
files_option() { # remote option
  R="[$1]" K=$2 awk '$0 == ENVIRON["R"] { on = 1; next } /^\[/ { on = 0 }
    on && match($0, /^[^=]*=/) { k = substr($0, 1, RLENGTH - 1); gsub(/[ \t]/, "", k)
      if (k == ENVIRON["K"]) { v = substr($0, RLENGTH + 1); sub(/^[ \t]+/, "", v); print v; exit } }' "$(files_dir)/rclone.conf"
}

# Sign in to an account and read its free space. Sets FILES_SAID to the space, or to the error.
files_try() { # remote [rclone options]
  local name=$1 out
  shift
  if out=$(rclone_run about "$name:" --json --retries 1 --low-level-retries 1 --contimeout 20s "$@" </dev/null 2>&1); then
    FILES_SAID=$(sed -n '/^{/,/^}/p' <<<"$out" | python3 -c '
import json, sys
d = json.load(sys.stdin)
if d.get("total") == 0 and not d.get("used"):
    print("NOSPACE")
elif "free" in d and "total" in d:
    print("%.1f GB free of %.1f GB" % (d["free"] / 2**30, d["total"] / 2**30))' 2>/dev/null) || FILES_SAID=""
    return 0
  fi
  FILES_SAID=$(grep -E 'ERROR|CRITICAL|Failed' <<<"$out" | tail -n 1 | cut -c 1-300)
  return 1
}

# Mega locks an account after too many sign-ins, so this makes two at most, and
# after "too many" none for a day.
files_mega_code() { # remote: sign in with a code that is still valid; rclone then keeps the session
  local name=$1 code tries=0
  echo "  $name uses two-factor sign-in. A code lasts about 30 seconds and works once, so wait for a new one"
  echo "  to appear in your authenticator app, then type it straight away. It's used at once."
  while :; do
    code=$(ask "6-digit code for $name (Enter to skip)")
    code=${code//[[:space:]]/}
    [[ -n $code ]] || return 1
    [[ $code =~ ^[0-9]{6}$ ]] || { warn "that isn't 6 digits"; continue; }
    [[ -z $(files_option "$name" session_id) ]] ||
      rclone_run config update "$name" session_id "" master_key "" --non-interactive </dev/null >/dev/null 2>&1 || true
    if RCLONE_MEGA_2FA=$code files_try "$name"; then return 0; fi
    [[ $FILES_SAID == *"The upload failed"* ]] || return 1 # Mega's way of saying: wrong code
    tries=$((tries + 1))
    if ((tries >= 2)); then
      FILES_SAID="Mega refused two codes. To keep the account safe, that's all for now: check the phone's clock is set automatically, then run ./install.sh --files again later"
      return 1
    fi
    warn "Mega refused that code. Wait for the next one; this is the last try for now."
  done
}

# The tunnel that brings rclone's sign-in page to the user's own browser. An SSH
# session knows the address and port they reached this server at.
files_tunnel() {
  local host port
  read -r _ _ host port <<<"${SSH_CONNECTION:-}" || true
  [[ -n $port && $port != 22 ]] && port=" -p $port" || port=""
  echo "ssh -L 53682:localhost:53682$port $(id -un)@${host:-$(hostname)}"
}

files_browser_help() {
  cat <<MSG
  rclone asks "Use web browser to automatically authenticate?". Answer one of:
    y  (easiest) First, on the computer with your browser, open a second terminal, run this
       and leave it open:
         $(files_tunnel)
       (the same address you normally use to reach this server; not needed if the browser is on
       this server). Then answer y here, and open the http://127.0.0.1:53682/auth?... link rclone
       prints in that browser. It says "Got code" here when it worked. Nothing to copy back.
    n  If rclone is installed on that computer: answer n, run the "rclone authorize" command it
       prints there, sign in, and paste the whole result (the text between the arrows) back here.
       Without that paste nothing is saved. Answered n by mistake? Ctrl+C, then ./install.sh --files.
MSG
}

# What an account still needs before it can work, from what is saved (nothing is contacted).
files_unfinished() { # remote: prints "code", "browser" or nothing
  local name=$1 kind
  kind=$(files_option "$name" type)
  if [[ $kind == mega && -n $(files_option "$name" 2fa) && -z $(files_option "$name" session_id) ]]; then
    echo code
  elif [[ $kind =~ ^(drive|pcloud|onedrive|dropbox|box)$ && -z $(files_option "$name" token)$(files_option "$name" service_account_file)$(files_option "$name" access_token) ]]; then
    echo browser
  fi
}

files_browser_signin() { # remote type
  local name=$1 kind=$2 other
  echo "  $name signs in through a browser."
  files_browser_help
  [[ $kind != drive ]] || echo '  At "Configure this as a Shared Drive (Team Drive)?" answer n: that is for Google Workspace teams.'
  rclone_run config reconnect "$name:" || return 1
  if files_try "$name"; then return 0; fi
  if [[ $kind == pcloud && $FILES_SAID == *access_token* ]]; then
    # pCloud keeps each account in the US or the EU, and a pasted token doesn't say which.
    other=eapi.pcloud.com
    [[ $(files_option "$name" hostname) != "$other" ]] || other=api.pcloud.com
    if files_try "$name" --pcloud-hostname "$other"; then
      rclone_run config update "$name" hostname "$other" config_refresh_token=false --non-interactive </dev/null >/dev/null 2>&1
      return 0
    fi
  fi
  return 1
}

# Sign in to one account now, asking for what it lacks, so problems show here
# and not hours later.
files_connect() { # remote
  local name=$1 kind done=0 until needs
  kind=$(files_option "$name" type)
  needs=$(files_unfinished "$name")
  FILES_SAID=""
  until=$(cat "$(files_dir)/.wait-$name" 2>/dev/null) || until=0
  if [[ $until =~ ^[0-9]+$ ]] && (($(date +%s) < until)); then
    warn "$name: left alone until $(date -d "@$until" '+%a %H:%M'), because the provider said there were too many sign-ins"
    return 1
  fi
  if [[ $needs == code ]]; then
    files_mega_code "$name" && done=1 # the saved code has expired: don't even try it
  elif [[ $needs == browser ]]; then
    files_browser_signin "$name" "$kind" && done=1
  elif files_try "$name"; then
    done=1
  elif [[ $kind == mega && $FILES_SAID == *@(Multi-factor|"expired user session")* ]]; then
    files_mega_code "$name" && done=1
  elif [[ $kind =~ ^(drive|pcloud|onedrive|dropbox|box)$ && $FILES_SAID == *@(token|reconnect|invalid_grant)* ]]; then
    warn "$name: its sign-in has expired or was refused"
    files_browser_signin "$name" "$kind" && done=1
  fi
  if ((done)); then
    if [[ $FILES_SAID == NOSPACE ]]; then
      warn "$name: signed in, but the provider gives it no storage (0 GB), so nothing can be saved there"
      [[ $kind != filen ]] || echo "    Filen decides that at sign-up, from the connection used, and doesn't add it later (docs/files.md)."
      return 0
    fi
    rm -f "$(files_dir)/.wait-$name"
    printf '%s\n' "$name" >>"$(files_dir)/.resume" # files-sync may use it again
    ok "$name: connected${FILES_SAID:+, $FILES_SAID}"
    return 0
  fi
  case $kind:$FILES_SAID in
    mega:*"Too many concurrent IP"*)
      echo $(($(date +%s) + 86400)) >"$(files_dir)/.wait-$name"
      warn "$name: Mega is refusing sign-ins after too many of them. It's left alone for a day; check meanwhile that you can sign in on mega.nz, then run ./install.sh --files" ;;
    mega:*"not found"*) warn "$name: Mega doesn't know this email and password; change them in rclone (e = edit)" ;;
    *:) warn "$name: skipped, not connected; run ./install.sh --files to sign in" ;;
    *) warn "$name: not connected: $FILES_SAID" ;;
  esac
  return 1
}

# Several accounts at one provider: most allow one free account per person, and
# can suspend them all. Only used once you say it's fine; until then the first is.
files_several() {
  local kind names label answer
  for kind in mega koofr pcloud filen; do
    names=$(files_json several "$kind")
    [[ -n $names ]] || continue
    label=${kind^}
    warn "you have more than one $label account: $names"
    echo "    Most providers allow one free account per person: Koofr's and pCloud's terms say so, and that they"
    echo "    can suspend the others. Say y only if these belong to different people, or are paid for."
    answer=$(ask "Use them all? y/n" n)
    if [[ $answer == [yY]* ]]; then files_json allow "$kind"; else ok "only the first $label account is used; the others are never contacted"; fi
  done
}

# Reads and changes files.json; every setting it isn't asked to change stays.
#   check                  is it usable? If not, says why
#   list GROUP             the accounts in library, mirror or browse
#   groups LIB MIR BROWSE  set the groups (JSON lists)
#   new / gone             in rclone but in no group / in a group but no longer in rclone
#   add NAME GROUP / tidy  put an account in a group / take out those that are gone
#   same KIND              a one-per-person provider's accounts in the groups
#   several KIND           the same, if there are more than one and you haven't allowed it
#   allow KIND / used      allow it / the accounts to sign in to
files_json() {
  python3 - "$(files_dir)" "$@" <<'PY'
import configparser, json, os, sys
folder, command, *args = sys.argv[1:]
path = os.path.join(folder, "files.json")
GROUPS, ONE_EACH = ("library", "mirror", "browse"), ("mega", "koofr", "pcloud", "filen")
data = {"root": "Dragonfly", "library": [], "mirror": [], "browse": [], "mirrorHour": 3,
        "healthDays": 30, "trashDays": 30, "severalAllowed": []}
try:
    with open(path, encoding="utf-8") as f:
        saved = json.load(f)
    for key in (*GROUPS, "severalAllowed"):
        if not isinstance(saved.get(key, []), list):
            raise ValueError(f'"{key}" must be a list')
    data.update(saved)
except FileNotFoundError:
    pass
except (ValueError, AttributeError) as e:
    sys.exit(f"  ! {path} can't be used: {e}. Correct it, or delete it to choose the groups again")
conf = configparser.RawConfigParser(strict=False)
conf.read(os.path.join(folder, "rclone.conf"), encoding="utf-8")
grouped = [n for g in GROUPS for n in data[g]]
names = [n for n in grouped if conf.has_section(n)]
kind_of = lambda n: conf.get(n, "type", fallback="")
of = lambda k: [n for n in names if kind_of(n) == k]
allowed = data["severalAllowed"]
def save():
    os.umask(0o077)
    text = ",\n".join(f"  {json.dumps(k)}: {json.dumps(v)}" for k, v in data.items())
    with open(path, "w", encoding="utf-8") as f:
        f.write("{\n" + text + "\n}\n")
if command == "list":
    print(" ".join(data[args[0]]))
elif command == "groups":
    data.update(zip(GROUPS, map(json.loads, args)))
    # A yes to several accounts was about the ones there then: ask again for a new one.
    added = {kind_of(n) for g in GROUPS for n in data[g] if n not in grouped}
    data["severalAllowed"] = [k for k in allowed if k not in added]
    save()
elif command == "new":
    print("\n".join(n for n in conf.sections() if n not in grouped))
elif command == "gone":
    print(" ".join(n for n in grouped if n not in names))
elif command == "tidy":
    data.update({g: [n for n in data[g] if n in names] for g in GROUPS})
    save()
elif command == "add":
    data[args[1]] = [*data[args[1]], args[0]]
    save()
elif command == "same" and args[0] in ONE_EACH:
    print(", ".join(of(args[0])))
elif command == "several" and args[0] not in allowed and len(of(args[0])) > 1:
    print(", ".join(of(args[0])))
elif command == "allow":
    data["severalAllowed"] = sorted({*allowed, args[0]})
    save()
elif command == "used":
    held = {n for k in ONE_EACH if k not in allowed for n in of(k)[1:]}
    print("\n".join(n for n in names if n not in held))
PY
}
files_used() { files_json used; }

# Accounts you added, renamed or deleted in rclone: fit them into the groups,
# which otherwise stay as they are.
files_fit_groups() {
  local gone new name kind same group answer
  gone=$(files_json gone)
  if [[ -n $gone ]]; then
    files_json tidy
    warn "no longer in rclone, so taken out of the groups: $gone"
  fi
  new=$(files_json new)
  [[ -n $new ]] || return 0
  echo "  New accounts. For each: a = the library (the phone backs up here), b = the mirror (the second copy),"
  echo "  f = shown in the file manager only, Enter = don't use it for now."
  # On descriptor 3, so the questions can read the terminal.
  while IFS= read -r name <&3; do
    answer=$(ask "$name: a, b or f")
    case $answer in
      [aA]) group=library ;;
      [bB]) group=mirror ;;
      [fF]) group=browse ;;
      *) ok "$name: not used; run ./install.sh --files again to add it"; continue ;;
    esac
    kind=$(files_option "$name" type)
    same=$(files_json same "$kind")
    if [[ -n $same ]]; then
      echo "    You already use $same at the same provider. Most allow one free account per person, and can"
      echo "    suspend the others."
      answer=$(ask "Do they and $name all belong to different people, or are they paid for? y/n" n)
      [[ $answer == [yY]* ]] || { ok "$name: not used, and never contacted"; continue; }
      files_json allow "$kind"
    fi
    files_json add "$name" "$group"
    ok "$name: added; the other accounts and settings are unchanged"
  done 3<<<"$new"
}

files_connect_all() { # remotes, one per line
  local name waiting=0
  step "signing in to each account"
  # On descriptor 3, so the questions can read the terminal.
  while IFS= read -r name <&3; do
    [[ -n $name ]] || continue
    files_connect "$name" || waiting=$((waiting + 1))
  done 3<<<"$1"
  ((waiting == 0)) || warn "$waiting account(s) not connected yet. The others work without them; run ./install.sh --files again for these"
}

# While you change accounts, files-sync mustn't use (or sign in to) them.
files_pause() {
  [[ -n $(compose ps -q --status running files-sync 2>/dev/null) ]] || return 0
  trap 'compose start files-sync </dev/null >/dev/null 2>&1 || true' EXIT
  compose stop files-sync </dev/null >/dev/null 2>&1 || true
}

configure_files_accounts() {
  local dir remotes answer name unfinished=""
  dir=$(files_dir)
  remotes=$(files_remotes)
  [[ -t 0 ]] || { [[ -n $remotes ]] || warn "no cloud accounts yet: run ./install.sh --files from a terminal"; return 0; }
  if [[ -z $remotes ]]; then
    answer=y
  else
    ok "cloud accounts in rclone: $(tr '\n' ' ' <<<"$remotes")"
    while IFS= read -r name; do
      [[ -z $(files_unfinished "$name") ]] || unfinished+=" $name"
    done <<<"$remotes"
    [[ -z $unfinished ]] || warn "not signed in yet:$unfinished. No need to edit them: answer n here, and you're asked for what they lack"
    answer=$(ask "Add or change cloud accounts now? y/n" n)
  fi
  files_pause
  if [[ $answer == [yY]* ]]; then
    cat <<'MSG'
  Add each cloud account with rclone: n = new remote, a short name (mega, koofr, gdrive, pcloud, filen),
  the provider's number, then its questions. Press Enter for anything not mentioned here. q when all are in.
    Mega          email and password. 2fa: any 6 digits if you use two-factor sign-in, else Enter;
                  you're asked for a fresh code right after this.
    Koofr         email and an app password (Koofr > Preferences > Password > App passwords).
    Filen         email, password and an API key (the Filen CLI's export-api-key command).
    Google Drive  your own client_id and client_secret (Google is retiring rclone's shared one),
                  scope 1 (full access), Shared Drive: n.
    pCloud        client_id and client_secret: Enter (leaving them blank is right).
  To correct an account, e = edit: the same questions, Enter keeps what is there.
  Google Drive and pCloud sign in through your browser:
MSG
    files_browser_help
    echo "  More help: docs/files.md, \"Signing in through a browser\"."
    rclone_run config || warn "rclone config ended with an error"
    remotes=$(files_remotes)
  fi
  [[ -n $remotes ]] || { warn "no cloud accounts yet; run ./install.sh --files again to add them"; return 0; }
  files_json check || return 0
  if [[ -f $dir/files.json ]]; then
    echo "  Library: $(files_json list library)"
    echo "  Mirror:  $(files_json list mirror)"
    answer=$(ask "Keep these groups? New accounts are added to them next. y/n" y)
    if [[ $answer == [yY]* ]]; then
      files_fit_groups
      if [[ -n $(files_json list library) ]]; then
        files_several
        files_connect_all "$(files_used)"
        return 0
      fi
      warn "group A has no account left; choose the groups again"
    fi
  fi
  echo "  Group A, the library: the phone backs up here. Group B, the mirror: a second copy of group A."
  echo "  Give each group about the same free space; the library can't hold more than the mirror can copy."
  echo "  Your accounts: $(tr '\n' ' ' <<<"$remotes")"
  local lib mir browse
  lib=$(ask "Group A accounts (space-separated)" "$(files_json list library)")
  mir=$(ask "Group B accounts (space-separated, - for none)" "$(files_json list mirror)")
  browse=$(files_json list browse)
  browse=$(ask "Other accounts to show in the file browser only (- for none)" "${browse:--}")
  [[ $mir != - ]] || mir=""
  [[ $browse != - ]] || browse=""
  lib=$(json_names "$lib" "$remotes")
  mir=$(json_names "$mir" "$remotes")
  browse=$(json_names "$browse" "$remotes")
  [[ $lib != "[]" ]] || { warn "group A needs at least one account; run ./install.sh --files again"; return 0; }
  [[ $mir != "[]" ]] || warn "no group B: the library will have no second copy, and the phone won't remove anything"
  files_json groups "$lib" "$mir" "$browse"
  ok "groups saved in $dir/files.json (edit it to change the mirror hour and the rest; docs/files.md)"
  files_several
  files_connect_all "$(files_used)"
}

configure_files() { # 0: just repair, without questions about accounts
  say "Dragonfly Files"
  local dir tz accounts=${1:-1}
  dir=$(files_dir)
  mkdir -p "$dir" "$SERVICES_DIR"
  chmod 700 "$dir"
  env_put "$COMPOSE_ENV" FILES_ENABLED 1
  env_put "$COMPOSE_ENV" FILES_CONFIG_DIR "$dir"
  env_put "$COMPOSE_ENV" FILES_UID "$(id -u)"
  env_put "$COMPOSE_ENV" FILES_GID "$(id -g)"
  env_put "$COMPOSE_ENV" FILES_UPSTREAM http://files-browser:5244
  [[ -n $(env_get "$COMPOSE_ENV" FILES_ADMIN_PASSWORD) ]] || env_put "$COMPOSE_ENV" FILES_ADMIN_PASSWORD "$(openssl rand -hex 24)"
  [[ -n $(env_get "$COMPOSE_ENV" FILES_WEBDAV_PASSWORD) ]] || env_put "$COMPOSE_ENV" FILES_WEBDAV_PASSWORD "$(openssl rand -hex 24)"
  [[ -n $(env_get "$COMPOSE_ENV" FILES_CONTROL_TOKEN) ]] || env_put "$COMPOSE_ENV" FILES_CONTROL_TOKEN "$(openssl rand -hex 24)"
  tz=$(timedatectl show -p Timezone --value 2>/dev/null || cat /etc/timezone 2>/dev/null || true)
  env_has "$COMPOSE_ENV" FILES_TZ || env_put "$COMPOSE_ENV" FILES_TZ "${tz:-UTC}"
  set_profile files on
  docker image inspect "$RCLONE_IMAGE" >/dev/null 2>&1 || docker pull -q "$RCLONE_IMAGE" </dev/null >/dev/null ||
    warn "couldn't pull $RCLONE_IMAGE"
  if ((accounts)); then
    configure_files_accounts
  elif [[ ! -f $dir/files.json ]]; then
    warn "no groups yet ($dir/files.json): run ./install.sh --files"
  fi
  # The Open link on its Dev row.
  cat >"$SERVICES_DIR/$FILES_MANIFEST" <<JSON
{
  "schema": 1,
  "id": "dragonfly-files",
  "description": "Phone backup and every cloud account in one place",
  "url": "$(env_get "$ENV_FILE" PUBLIC_URL)/files/",
  "container": "files-browser",
  "icon": "mdi:folder-multiple-image"
}
JSON
  chmod 644 "$SERVICES_DIR/$FILES_MANIFEST"
  ok "on: the Files page at $(env_get "$ENV_FILE" PUBLIC_URL)/storage, the file manager at $(env_get "$ENV_FILE" PUBLIC_URL)/files/"
}

# The normal install asks once; --files sets it up, --files-off turns it off.
maybe_files() {
  if files_on; then
    configure_files 0
  elif ! env_has "$COMPOSE_ENV" FILES_ENABLED && [[ -t 0 ]]; then
    local answer
    echo
    echo "  Dragonfly Files (optional): back up your phone's camera and the things you choose to keep"
    echo "  to free cloud accounts over Wi-Fi, keep a second copy, and browse every account here."
    answer=$(ask "Set it up now? (later: ./install.sh --files) y/n" n)
    if [[ $answer == [yY]* ]]; then configure_files; else env_put "$COMPOSE_ENV" FILES_ENABLED 0; fi
  fi
}

files_off() {
  say "Dragonfly Files"
  env_put "$COMPOSE_ENV" FILES_ENABLED 0
  env_put "$COMPOSE_ENV" FILES_UPSTREAM ""
  set_profile files off
  rm -f "${SERVICES_DIR:?}/$FILES_MANIFEST"
  compose --profile files rm -sf files-sync files-browser </dev/null >/dev/null 2>&1 || true
  ok "off; your accounts and groups stay in $(files_dir), and your files stay in your accounts"
}

files_phone() {
  say "Dragonfly Files: your phone"
  files_on || die "Dragonfly Files is off; set it up first: ./install.sh --files"
  local out="$HOME/dragonfly-phone"
  mkdir -p "$out"
  chmod 700 "$out"
  (umask 077 && compose exec -T files-sync python3 /app/dragonfly_files.py phone-config </dev/null >"$out/rclone.conf") ||
    die "couldn't make it; is Files running? ./install.sh --status"
  cp "$DIR/deploy/files/phone/dragonfly-backup.sh" "$out/"
  ok "made $out/rclone.conf (it can read and write your library accounts: keep it private) and dragonfly-backup.sh"
  cat <<MSG
  On the phone, install these two from F-Droid (Google Play has no Termux:API, and its Termux doesn't fit it):
    https://f-droid.org/packages/com.termux/
    https://f-droid.org/packages/com.termux.api/
  Open Termux, then:
    pkg install -y openssh
    scp $(id -un)@$(hostname):dragonfly-phone/{rclone.conf,dragonfly-backup.sh} ~/
    mkdir -p ~/.config/rclone && mv ~/rclone.conf ~/.config/rclone/ && chmod 600 ~/.config/rclone/rclone.conf
    bash ~/dragonfly-backup.sh setup
    dragonfly-backup run
  (Over Tailscale, use this server's Tailscale name or address.) Then delete $out here.
MSG
}

files_status() {
  files_on || return 0
  if [[ -n $(compose ps -q --status running files-sync 2>/dev/null) ]]; then
    ok "Files: files-sync running"
    compose exec -T files-sync python3 /app/dragonfly_files.py check-config </dev/null 2>/dev/null | sed 's/^/    /' || true
  else
    warn "Files: files-sync isn't running: docker compose --project-directory $DEPLOY logs files-sync"
  fi
  if [[ -n $(compose ps -q --status running files-browser 2>/dev/null) ]]; then
    ok "Files: the file browser is running at $(env_get "$ENV_FILE" PUBLIC_URL)/files/"
  else
    warn "Files: files-browser isn't running: docker compose --project-directory $DEPLOY logs files-browser"
  fi
}

build() {
  say "Building"
  step "building the image (the first time takes several minutes)"
  DRAGONFLY_REVISION=$(git -C "$DIR" rev-parse --short=7 HEAD 2>/dev/null || true)
  export DRAGONFLY_REVISION
  compose build --pull </dev/null >/dev/null 2>"$DEPLOY/.build.log" || {
    tail -n 30 "$DEPLOY/.build.log" | sed 's/^/      /'
    die "the build failed; the full log is in $DEPLOY/.build.log"
  }
  rm -f "$DEPLOY/.build.log"
  ok "image built: $(code_version)"
}

# The version checked out here: VERSION and the git commit.
code_version() {
  local rev
  rev=$(git -C "$DIR" rev-parse --short=7 HEAD 2>/dev/null || echo unknown)
  printf '%s (%s)' "$(tr -d ' \n' <"$DIR/VERSION" 2>/dev/null || echo unknown)" "$rev"
}

# The version the running container was built from; empty when it isn't running.
running_version() {
  compose exec -T dragonfly cat /app/version 2>/dev/null </dev/null | tr -d '\r\n' || true
}

show_version() {
  local live code
  code=$(code_version)
  live=$(running_version)
  if [[ -z $live ]]; then
    warn "not running; the code here is $code"
  elif [[ $live == "$code" ]]; then
    ok "version $live"
  else
    warn "running $live, but the code here is $code: ./install.sh rebuilds it"
  fi
}

start() {
  say "Starting"
  check_port
  compose_up || die "docker compose couldn't start it (see the error above)"
  wait_ready
  ok "running on 127.0.0.1:$PORT"
}

wait_ready() {
  step "waiting for it to answer (up to ${READY_TIMEOUT}s)"
  local deadline=$((SECONDS + READY_TIMEOUT))
  until [[ $(curl -s -o /dev/null -m 3 -w '%{http_code}' "http://127.0.0.1:$PORT/ping") == 200 ]]; do
    if ((SECONDS >= deadline)) || ! running; then
      bad "it didn't start. Last log lines:"
      compose logs --tail 30 2>&1 | sed 's/^/      /'
      exit 1
    fi
    sleep 2
  done
}

publish() {
  ((SERVE)) || return 0
  step "sharing it on your Tailscale network (needs sudo)"
  # Output stays visible: if HTTPS is not yet enabled for the tailnet,
  # tailscale prints a link to enable it and waits until you do.
  if sudo tailscale serve --bg --https="$PORT" "http://127.0.0.1:$PORT"; then
    ok "shared at $(url)"
  else
    warn "couldn't share it over Tailscale; it still works at http://localhost:$PORT on the server"
    echo "    If you shared it before, that still works. Otherwise run this in a terminal on the server:"
    echo "      sudo tailscale serve --bg --https=$PORT http://127.0.0.1:$PORT"
  fi
}

# Container control and discovery need Dragonfly's socket proxy. Without it
# everything else still works, so this only warns and explains.
check_control() {
  local proxy reply json count protected strays
  proxy=$(compose exec -T dragonfly printenv DOCKER_PROXY_URL </dev/null 2>/dev/null) || proxy=""
  if [[ -z $proxy ]]; then
    step "container control is off (DOCKER_PROXY_URL is blank in $COMPOSE_ENV)"
    return 0
  fi
  # Another socket proxy on the network would answer to the same name;
  # Dragonfly brings its own.
  strays=$(docker network inspect -f '{{range .Containers}}{{.Name}} {{end}}' "$PROXY_NETWORK" 2>/dev/null |
    tr ' ' '\n' | { grep -v -e '^$' -e '^dragonfly-' || true; } | tr '\n' ' ')
  [[ -z ${strays// /} ]] ||
    warn "other containers on the \"$PROXY_NETWORK\" network: ${strays% }; remove them from it, Dragonfly runs its own socket proxy"
  reply=$(compose exec -T dragonfly sh -c 'wget -q -T 3 -O - "$DOCKER_PROXY_URL/_ping" 2>&1' </dev/null 2>/dev/null) || true
  if [[ $reply == OK ]]; then
    json=$(compose exec -T dragonfly wget -q -T 5 -O - http://127.0.0.1:7801/containers </dev/null 2>/dev/null) || json=""
    count=$({ grep -o '"name":' <<<"$json" || true; } | wc -l | tr -d ' ')
    protected=$({ grep -o '"protected":true' <<<"$json" || true; } | wc -l | tr -d ' ')
    ok "container control: tracking $count container(s), $protected protected (new ones appear on their own)"
    if ((count > 0)) && [[ $json != *'"logsUrl"'* ]]; then
      step "no Logs links: put Dozzle on the \"$LOGS_NETWORK\" network and run ./install.sh again, set DOZZLE_URL in $ENV_FILE, or give a manifest \"role\": \"logs\""
    fi
    [[ -z $json || $json == *'"metricsUrl"'* ]] ||
      step "no Metrics link: set BESZEL_URL in $ENV_FILE, or give a manifest \"role\": \"metrics\""
    return 0
  fi
  if [[ -z $(compose ps -q --status running socket-proxy 2>/dev/null) ]]; then
    warn "container control: the socket proxy isn't running; run ./install.sh to start it"
    warn "if it keeps stopping: docker compose --project-directory $DEPLOY logs socket-proxy"
  elif [[ $reply == *403* ]]; then
    warn "container control: the socket proxy refused Dragonfly (is another container named \"socket-proxy\" on \"$PROXY_NETWORK\"?)"
  else
    warn "container control: the socket proxy doesn't answer: docker compose --project-directory $DEPLOY logs socket-proxy"
  fi
  warn "or turn container control off: set DOCKER_PROXY_URL= in $COMPOSE_ENV, then run ./install.sh"
}

# What the running container reports about this server and alerts.
verify() {
  local logs line age
  logs=$(compose logs --no-log-prefix 2>&1 || true)
  line=$(grep -E 'server checks updated' <<<"$logs" | tail -n 1 | sed 's/^[0-9/]* [0-9:]* //') || true
  [[ -z $line ]] || ok "${line/server checks updated: /this server: }"
  # grep finds nothing when all is well; under pipefail that must not end the script.
  { grep -o 'service manifest .* rejected: .*' <<<"$logs" || true; } | sort -u | while IFS= read -r line; do warn "$line"; done
  # Manifests hold no secrets; the container must be able to read them.
  find "$SERVICES_DIR" -maxdepth 1 -name '*.json' ! -perm -o=r -exec chmod a+r {} + 2>/dev/null || true
  if [[ -f $FACTS_DIR/facts.json ]]; then
    age=$(($(date +%s) - $(stat -c %Y "$FACTS_DIR/facts.json")))
    if ((age < 180)); then
      ok "native services: host facts are fresh (${age}s old)"
    else
      warn "host facts are ${age}s old: systemctl --user status $FACTS_UNIT.timer"
    fi
  fi
  if systemctl --user is-active --quiet "$CONTROL_UNIT.path" 2>/dev/null; then
    ok "native services: $CONTROL_UNIT.path is waiting for Start, Stop and Restart"
  elif [[ -f $UNIT_DIR/$CONTROL_UNIT.path ]]; then
    warn "$CONTROL_UNIT.path isn't running, so native service buttons won't work: systemctl --user status $CONTROL_UNIT.path"
  fi
  if grep -q 'configuredProviders=\[[^]]*telegram' <<<"$logs"; then
    ok "Telegram alerts active"
  fi
  check_control
}

summary() {
  local user
  user=$(env_get "$ENV_FILE" GLANCE_USER)
  say "Done"
  cat <<MSG
  Open ${C_BOLD}$(url)/apps${C_OFF}
    1. Sign in with Google: $(env_get "$ENV_FILE" ALLOWED_EMAILS)
    2. Then the dashboard login: user "$user" and the password you chose.
  Everything on this server is under Apps > Dev, A to Z, and in Gatus at $(url)/gatus/
  Each container shows its RAM and CPU there, with Stop, Start and Restart; so do native services.

  If Google says "redirect_uri_mismatch", add this to your OAuth client's redirect URIs:
    $(url)/oauth2/callback
MSG
  [[ -n $(env_get "$ENV_FILE" TELEGRAM_BOT_TOKEN) ]] || printf '\n  No Telegram alerts yet (optional): ./install.sh --telegram\n'
  if files_on; then
    printf '\n  Dragonfly Files: %s/files/ (status under Apps > Dev). Your phone: ./install.sh --files-phone\n' "$(url)"
  else
    printf '\n  Phone backup and all your cloud accounts in one place (optional): ./install.sh --files\n'
  fi
  cat <<MSG

  ${C_DIM}Optional widgets: add ICS_MINE (calendar), TODOIST_TOKEN or TMDB_TOKEN to
  $ENV_FILE, then run ./install.sh again.${C_OFF}

  ./install.sh --status    is it running, and what is it checking?
  ./install.sh --update    get the latest version
  ./install.sh --version   which version is running
  docker compose --project-directory $DEPLOY logs -f    live logs
MSG
}

show_status() {
  say "Dragonfly"
  if running; then ok "container running"; else bad "container not running (start it: ./install.sh)"; fi
  show_version
  if [[ $(curl -s -o /dev/null -m 3 -w '%{http_code}' "http://127.0.0.1:$PORT/ping") == 200 ]]; then
    ok "answering on 127.0.0.1:$PORT"
  else
    bad "not answering on 127.0.0.1:$PORT"
  fi
  if ((SERVE)); then
    if grep -q ":$PORT" <<<"$(tailscale serve status 2>/dev/null)"; then ok "shared at $(url)"; else warn "not shared over Tailscale (./install.sh shares it)"; fi
  fi
  local missing
  missing=$(missing_settings "$ENV_FILE")
  if [[ -n $missing ]]; then
    warn "settings in .env.example that $ENV_FILE lacks (./install.sh --env adds them, blank):"
    show_missing "$missing"
  fi
  running || return 0
  verify
  files_status
  local failing
  failing=$(compose logs --since 10m --no-log-prefix 2>&1 | grep 'watchdog.executeEndpoint.*success=false' |
    sed -n 's/.*group=\([^;]*\); endpoint=\([^;]*\);.*/\1 · \2/p' | sort -u) || true
  if [[ -n $failing ]]; then
    warn "failing checks in the last 10 minutes:"
    sed 's/^/      /' <<<"$failing"
  else
    ok "no failing checks in the last 10 minutes"
  fi
}

remove() {
  say "Remove Dragonfly"
  if [[ -t 0 ]]; then
    local answer
    answer=$(ask "Stop and remove the container? Settings in .env are kept. y/n" n)
    [[ $answer == [yY]* ]] || { step "kept"; return 0; }
  fi
  compose down
  remove_facts
  ((SERVE)) && { sudo tailscale serve --https="$PORT" off >/dev/null 2>&1 || true; }
  ok "removed (settings kept in $ENV_FILE; check history is not kept)"
}

update() {
  say "Updating"
  if git -C "$DIR" rev-parse --abbrev-ref '@{u}' >/dev/null 2>&1; then
    git -C "$DIR" pull --ff-only || die "couldn't pull the latest code (local changes?)"
    ok "code up to date"
  else
    warn "no upstream branch to pull from; rebuilding the current code"
  fi
}

install() {
  [[ -t 0 ]] && printf '%sSets up Dragonfly here and checks everything that runs on this server. Safe to run again.%s\n' "$C_DIM" "$C_OFF"
  configure_login
  configure_server
  configure_facts
  configure_control
  maybe_files
  build
  configure_password
  telegram_setup
  start
  publish
  sleep 3
  verify
  summary
}

main() {
  local action=install a rerun=()
  for a in "$@"; do
    case $a in
      --no-serve) SERVE=0 rerun+=(--no-serve) ;;
      --update) action=update ;;
      --telegram) action=telegram ;;
      --status) action=status ;;
      --version) action=version ;;
      --env) action="env" ;;
      --remove) action=remove ;;
      --restart) action=restart ;;
      --files) action=files ;;
      --files-phone) action=files-phone ;;
      --files-off) action=files-off ;;
      -h | --help) sed -n '2,15p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; return 0 ;;
      *) die "unknown option $a (see --help)" ;;
    esac
  done
  [[ $action == env ]] && { env_command; return 0; }
  load_settings
  [[ $action == version ]] && { show_version; return 0; }
  preflight
  case $action in
    install) install ;;
    update)
      update
      # Bash has already read this copy of the script; finish with the one just
      # pulled, so a new version's install steps (networks, settings) run too.
      exec "$DIR/install.sh" "${rerun[@]}"
      ;;
    status) show_status ;;
    remove) remove ;;
    files)
      [[ -f $ENV_FILE ]] || die "run ./install.sh first"
      configure_files
      build
      start
      trap - EXIT
      ok "Dragonfly Files is starting; it checks every account and its free space, then runs the first mirror"
      step "watch them: docker compose --project-directory $DEPLOY logs -f files-sync"
      step "your phone next: ./install.sh --files-phone"
      ;;
    files-phone) files_phone ;;
    files-off)
      files_off
      running && { compose_up && ok "restarted without Files"; }
      ;;
    restart)
      running || die "it isn't running; start it with ./install.sh"
      compose restart </dev/null >/dev/null
      wait_ready
      ok "restarted"
      ;;
    telegram)
      [[ -f $ENV_FILE ]] || die "run ./install.sh first"
      local before
      before=$(env_get "$ENV_FILE" TELEGRAM_BOT_TOKEN)/$(env_get "$ENV_FILE" TELEGRAM_CHAT_ID)
      telegram_setup 1
      if [[ $before != "$(env_get "$ENV_FILE" TELEGRAM_BOT_TOKEN)/$(env_get "$ENV_FILE" TELEGRAM_CHAT_ID)" ]] && running; then
        compose_up && ok "restarted with the new settings"
      elif files_on && running; then
        compose_up # starts the Files inbox again
      fi
      ;;
  esac
}

main "$@"
