#!/usr/bin/env bash
# Install Dragonfly on the home lab server, or repair it. Safe to run again.
#   ./install.sh              set up everything, asking only for what's missing
#   ./install.sh --update     pull the latest code, rebuild and restart
#   ./install.sh --telegram   set up or change Telegram alerts
#   ./install.sh --status     is it running, and what is it checking?
#   ./install.sh --env        add settings new in .env.example to .env (works anywhere)
#   ./install.sh --restart    restart it, e.g. after editing deploy/homelab/custom/
#   ./install.sh --remove     stop and remove the container (settings are kept)
# Add --no-serve to skip sharing it over Tailscale.
# Settings: .env (logins, alerts) and deploy/homelab/.env (paths and port).
# Commands that don't need the terminal read /dev/null, so they can't swallow typed answers.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY="$DIR/deploy/homelab"
ENV_FILE="$DIR/.env"
COMPOSE_ENV="$DEPLOY/.env"
IMAGE=dragonfly:homelab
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

# Paths and port live in deploy/homelab/.env, so a plain "docker compose" works
# later too, even under sudo (where $HOME would point at /root).
load_settings() {
  PORT=${DRAGONFLY_PORT:-$(env_get "$COMPOSE_ENV" DRAGONFLY_PORT)}
  PORT=${PORT:-8882}
  SERVICES_DIR=${HOMELAB_SERVICES_DIR:-$(env_get "$COMPOSE_ENV" HOMELAB_SERVICES_DIR)}
  SERVICES_DIR=${SERVICES_DIR:-$HOME/homelab/services}
  NETWORK=${HOMELAB_NETWORK:-$(env_get "$COMPOSE_ENV" HOMELAB_NETWORK)}
  NETWORK=${NETWORK:-homelab}
  PROXY_NETWORK=${DOCKER_PROXY_NETWORK:-$(env_get "$COMPOSE_ENV" DOCKER_PROXY_NETWORK)}
  PROXY_NETWORK=${PROXY_NETWORK:-docker-proxy}
  [[ $PORT =~ ^[0-9]+$ ]] || die "DRAGONFLY_PORT must be a number"
}

preflight() {
  [[ $(uname -s) == Linux ]] || die "run this on the server, for example: ssh -t SERVER '~/dragonfly/install.sh'"
  ((EUID != 0)) || die "run this as your normal user, not with sudo (it asks for sudo when it needs it)"
  command -v docker >/dev/null || die "Docker is not installed. The home lab setup (kmuxa/homelab) installs it, or see https://docs.docker.com/engine/install/ubuntu/"
  docker info >/dev/null 2>&1 || die "can't reach Docker. Are you in the docker group? If you were just added, log out and back in."
  local v
  v=$(docker compose version --short 2>/dev/null) || die "the Docker Compose plugin is missing: sudo apt install docker-compose-plugin"
  v=${v#v}
  [[ $(printf '%s\n%s\n' "$MIN_COMPOSE" "$v" | sort -V | head -n 1) == "$MIN_COMPOSE" ]] ||
    die "Docker Compose $v is too old; $MIN_COMPOSE or newer is needed. Install Docker from Docker's repository: https://docs.docker.com/engine/install/ubuntu/"
  command -v curl >/dev/null || die "curl is missing: sudo apt install curl"
  command -v openssl >/dev/null || die "openssl is missing: sudo apt install openssl"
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

# Home lab checks alert through Telegram, using a bot of your own.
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

# The inventory comes from the home lab's services/install.sh.
configure_homelab() {
  say "Home lab"
  local mount=$SERVICES_DIR
  if [[ ! -d $SERVICES_DIR ]]; then
    # Never create ~/homelab here: it would stop the home lab repo being cloned.
    mount="$DEPLOY/no-inventory"
    mkdir -p "$mount"
    warn "$SERVICES_DIR not found, so there are no home lab apps to check yet"
    warn "install them with the home lab's services/install.sh, then run ./install.sh again"
  elif [[ -f $SERVICES_DIR/monitoring.json ]]; then
    ok "inventory: $SERVICES_DIR/monitoring.json"
  else
    warn "no inventory yet in $SERVICES_DIR; Dragonfly picks it up when the home lab's install.sh writes it"
  fi
  if ! docker network inspect "$NETWORK" >/dev/null 2>&1; then
    docker network create "$NETWORK" >/dev/null
    ok "created the shared Docker network \"$NETWORK\""
  else
    ok "joining the Docker network \"$NETWORK\""
  fi
  # Container control reaches the home lab's socket proxy over this network
  # only. Internal: no route out, so nothing else can use it to reach Docker.
  if ! docker network inspect "$PROXY_NETWORK" >/dev/null 2>&1; then
    docker network create --internal "$PROXY_NETWORK" >/dev/null
    ok "created the internal Docker network \"$PROXY_NETWORK\" for the socket proxy"
  elif [[ $(docker network inspect -f '{{.Internal}}' "$PROXY_NETWORK") != true ]]; then
    warn "the Docker network \"$PROXY_NETWORK\" is not internal; recreate it with: docker network create --internal $PROXY_NETWORK"
  fi
  env_put "$COMPOSE_ENV" HOMELAB_SERVICES_DIR "$mount"
  env_put "$COMPOSE_ENV" HOMELAB_NETWORK "$NETWORK"
  env_put "$COMPOSE_ENV" DOCKER_PROXY_NETWORK "$PROXY_NETWORK"
  env_put "$COMPOSE_ENV" DRAGONFLY_PORT "$PORT"
}

check_port() {
  local owner
  owner=$(docker ps --filter "publish=$PORT" --format '{{.Label "com.docker.compose.project"}}' | sed -n 1p)
  [[ $owner != dragonfly-homelab ]] || return 0
  [[ $owner != gatus ]] ||
    die "the home lab's old Gatus is using port $PORT. Remove it first: ~/homelab/services/install.sh --remove gatus"
  if [[ -n $owner ]] || [[ -n $(ss -ltnH "sport = :$PORT" 2>/dev/null) ]]; then
    die "port $PORT is already in use${owner:+ by $owner}. Pick another: DRAGONFLY_PORT=8883 ./install.sh"
  fi
}

# Container control runs Dragonfly's own socket proxy (compose profile
# "control"), in the group that owns the Docker socket.
configure_control() {
  if env_has "$COMPOSE_ENV" DOCKER_PROXY_URL && [[ -z $(env_get "$COMPOSE_ENV" DOCKER_PROXY_URL) ]]; then
    env_put "$COMPOSE_ENV" COMPOSE_PROFILES ""
    compose --profile control rm -sf socket-proxy </dev/null >/dev/null 2>&1 || true
    step "container control is off (DOCKER_PROXY_URL is blank in $COMPOSE_ENV)"
    return 0
  fi
  local gid
  gid=$(stat -c %g /var/run/docker.sock 2>/dev/null) || gid=""
  if [[ ! $gid =~ ^[0-9]+$ ]]; then
    env_put "$COMPOSE_ENV" COMPOSE_PROFILES ""
    warn "can't read /var/run/docker.sock's group, so container control can't start"
    return 0
  fi
  env_put "$COMPOSE_ENV" DOCKER_GID "$gid"
  env_put "$COMPOSE_ENV" COMPOSE_PROFILES control
  ok "container control: every container is tracked, through Dragonfly's own socket proxy"
}

build() {
  say "Building"
  step "building the image (the first time takes several minutes)"
  compose build --pull </dev/null >/dev/null 2>"$DEPLOY/.build.log" || {
    tail -n 30 "$DEPLOY/.build.log" | sed 's/^/      /'
    die "the build failed; the full log is in $DEPLOY/.build.log"
  }
  rm -f "$DEPLOY/.build.log"
  ok "image built"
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
  fi
}

# Container control needs the home lab's socket proxy. Without it everything
# else still works, so this only warns and explains.
check_control() {
  local proxy reply json count protected strays
  proxy=$(compose exec -T dragonfly printenv DOCKER_PROXY_URL </dev/null 2>/dev/null) || proxy=""
  if [[ -z $proxy ]]; then
    step "container control is off (DOCKER_PROXY_URL is blank in $COMPOSE_ENV)"
    return 0
  fi
  # Another socket proxy on the network (an older home lab setup) would answer
  # to the same name; Dragonfly brings its own.
  strays=$(docker network inspect -f '{{range .Containers}}{{.Name}} {{end}}' "$PROXY_NETWORK" 2>/dev/null |
    tr ' ' '\n' | { grep -v -e '^$' -e '^dragonfly-homelab-' || true; } | tr '\n' ' ')
  [[ -z ${strays// /} ]] ||
    warn "other containers on the \"$PROXY_NETWORK\" network: ${strays% }; remove them from it, Dragonfly runs its own socket proxy"
  reply=$(compose exec -T dragonfly sh -c 'wget -q -T 3 -O - "$DOCKER_PROXY_URL/_ping" 2>&1' </dev/null 2>/dev/null) || true
  if [[ $reply == OK ]]; then
    json=$(compose exec -T dragonfly wget -q -T 5 -O - http://127.0.0.1:7801/containers </dev/null 2>/dev/null) || json=""
    count=$({ grep -o '"name":' <<<"$json" || true; } | wc -l | tr -d ' ')
    protected=$({ grep -o '"protected":true' <<<"$json" || true; } | wc -l | tr -d ' ')
    ok "container control: tracking $count container(s), $protected protected (new ones appear on their own)"
    if ((count > 0)) && [[ $json != *'"logsUrl"'* ]]; then
      step "no Logs links: add a \"dozzle\" app to the home lab inventory, or set DOZZLE_URL in $ENV_FILE"
    fi
    [[ -z $json || $json == *'"metricsUrl"'* ]] ||
      step "no Metrics link: add a \"beszel\" app to the home lab inventory, or set BESZEL_URL in $ENV_FILE"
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

# What the running container reports about the home lab and alerts.
verify() {
  local logs line
  logs=$(compose logs --no-log-prefix 2>&1 || true)
  if compose exec -T dragonfly test -e /homelab/monitoring.json </dev/null 2>/dev/null &&
    ! compose exec -T dragonfly test -r /homelab/monitoring.json </dev/null 2>/dev/null; then
    warn "Dragonfly can't read monitoring.json; fixing its permissions (it holds no secrets)"
    chmod a+r "$SERVICES_DIR/monitoring.json" || warn "run: chmod a+r $SERVICES_DIR/monitoring.json"
  fi
  line=$(grep -E 'home lab (checks updated|inventory .* (unavailable|rejected))' <<<"$logs" | tail -n 1 | sed 's/^[0-9/]* [0-9:]* //') || true
  if [[ $line == *updated* ]]; then
    ok "${line/checks updated: /checks: }"
  elif [[ -n $line ]]; then
    warn "$line"
  fi
  # grep finds nothing when all is well; under pipefail that must not end the script.
  { grep -o 'ignoring check .*' <<<"$logs" || true; } | sort -u | while IFS= read -r line; do warn "home lab inventory: $line"; done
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
  Open ${C_BOLD}$(url)/muxaase${C_OFF}
    1. Sign in with Google: $(env_get "$ENV_FILE" ALLOWED_EMAILS)
    2. Then the dashboard login: user "$user" and the password you chose.
  Home lab apps are under Muxaase > Others, and in Gatus at $(url)/gatus/
  Every container's RAM and CPU, with stop, start and restart: Muxaase > Top consumers.

  If Google says "redirect_uri_mismatch", add this to your OAuth client's redirect URIs:
    $(url)/oauth2/callback
MSG
  [[ -n $(env_get "$ENV_FILE" TELEGRAM_BOT_TOKEN) ]] || printf '\n  No Telegram alerts yet (optional): ./install.sh --telegram\n'
  cat <<MSG

  ${C_DIM}Optional widgets: add ICS_MINE (calendar), TODOIST_TOKEN or TMDB_TOKEN to
  $ENV_FILE, then run ./install.sh again.${C_OFF}

  ./install.sh --status    is it running, and what is it checking?
  ./install.sh --update    get the latest version
  docker compose --project-directory $DEPLOY logs -f    live logs
MSG
}

show_status() {
  say "Dragonfly"
  if running; then ok "container running"; else bad "container not running (start it: ./install.sh)"; fi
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
  [[ -t 0 ]] && printf '%sSets up Dragonfly here and checks every home lab app. Safe to run again.%s\n' "$C_DIM" "$C_OFF"
  configure_login
  configure_homelab
  configure_control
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
      --env) action="env" ;;
      --remove) action=remove ;;
      --restart) action=restart ;;
      -h | --help) sed -n '2,11p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; return 0 ;;
      *) die "unknown option $a (see --help)" ;;
    esac
  done
  [[ $action == env ]] && { env_command; return 0; }
  load_settings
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
      fi
      ;;
  esac
}

main "$@"
