#!/bin/sh
# Starts bridge, glance and gatus on localhost, then oauth2-proxy on $PORT in front.
# If any process exits, the container exits so the host restarts it.
set -eu

BIN_DIR=${BIN_DIR:-/app}
CONFIG_DIR=${CONFIG_DIR:-/app/config}

die() { echo "entrypoint: $*" >&2; exit 1; }

for v in OAUTH2_PROXY_CLIENT_ID OAUTH2_PROXY_CLIENT_SECRET OAUTH2_PROXY_COOKIE_SECRET \
         ALLOWED_EMAILS PUBLIC_URL GLANCE_SECRET_KEY GLANCE_USER GLANCE_PASSWORD_HASH; do
  eval "[ -n \"\${$v:-}\" ]" || die "$v is not set (see .env.example)"
done

# Which Dragonfly this is: VERSION and the git commit it was built from.
DRAGONFLY_VERSION=$(cat "$BIN_DIR/version" 2>/dev/null || echo unknown)
export DRAGONFLY_VERSION
echo "entrypoint: Dragonfly $DRAGONFLY_VERSION"

# 1. Public defaults (sign-in URLs, status pages, symbols…). Host env / .env always wins.
while IFS='=' read -r k v; do
  case "$k" in ''|'#'*) continue ;; esac
  eval "export $k=\"\${$k-$v}\""
done < "$CONFIG_DIR/defaults.env"

# 2. Glance refuses to start if any ${VAR} in its config is unset — even in comments.
#    Default every referenced-but-unset variable to empty so optional tokens stay optional.
for v in $(grep -rhoE '(^|[^\\])\$\{[A-Z0-9_]+\}' "$CONFIG_DIR" | sed -E 's/.*\$\{([A-Z0-9_]+)\}/\1/' | sort -u); do
  eval "export $v=\"\${$v-}\""
done

# 3. One inventory drives Gatus deployment checks and the bridge's dependency rows:
#    your own monitoring.local.json if the image has one, else the example inventory.
if [ -z "${MONITORING_CONFIG:-}" ]; then
  MONITORING_CONFIG=$CONFIG_DIR/monitoring.json
  [ -f "$CONFIG_DIR/monitoring.local.json" ] && MONITORING_CONFIG=$CONFIG_DIR/monitoring.local.json
fi
export MONITORING_CONFIG
export GATUS_CONFIG_PATH=/tmp/dragonfly-gatus
# Check history. A server keeps it across updates; elsewhere it starts afresh.
export GATUS_DB=${GATUS_DB:-/tmp/gatus.db}
mkdir -p "$GATUS_CONFIG_PATH"
cp "$CONFIG_DIR/gatus.yml" "$GATUS_CONFIG_PATH/providers.yml"
cp "$CONFIG_DIR/gatus-runtime.yml" "$GATUS_CONFIG_PATH/runtime.yml"
cp "$CONFIG_DIR/gatus-ui.yml" "$GATUS_CONFIG_PATH/ui.yml"
# Your own checks: every *.yml in GATUS_CUSTOM_DIR, which no generator writes.
GATUS_CUSTOM_DIR=${GATUS_CUSTOM_DIR:-$CONFIG_DIR/gatus.d}
if [ -d "$GATUS_CUSTOM_DIR" ]; then
  mkdir -p "$GATUS_CONFIG_PATH/custom"
  for f in "$GATUS_CUSTOM_DIR"/*.yml; do
    [ -f "$f" ] && cp "$f" "$GATUS_CONFIG_PATH/custom/"
  done
fi
# Writes deployments.yml, and server.yml from what runs on this server
# (containers, service manifests, host facts); the bridge server then rewrites
# server.yml whenever that changes.
"$BIN_DIR/bridge" -gatus-config "$GATUS_CONFIG_PATH/deployments.yml"

# The Files page is there only when Dragonfly Files is on.
GLANCE_CONFIG=$CONFIG_DIR/glance.yml
if [ -z "${FILES_UPSTREAM:-}" ]; then
  GLANCE_CONFIG=/tmp/dragonfly-glance.yml
  sed -e '/include: pages\/storage\.yml/d' -e "s#include: pages/#include: $CONFIG_DIR/pages/#" "$CONFIG_DIR/glance.yml" > "$GLANCE_CONFIG"
fi

# 4. oauth2-proxy: Google login, only the listed emails get in.
echo "$ALLOWED_EMAILS" | tr ', ' '\n\n' | sed '/^$/d' > /tmp/allowed-emails
export OAUTH2_PROXY_PROVIDER=google
export OAUTH2_PROXY_HTTP_ADDRESS="0.0.0.0:${PORT:-8000}"
export OAUTH2_PROXY_UPSTREAMS=http://127.0.0.1:7802
export OAUTH2_PROXY_REDIRECT_URL="${PUBLIC_URL%/}/oauth2/callback"
export OAUTH2_PROXY_AUTHENTICATED_EMAILS_FILE=/tmp/allowed-emails
export OAUTH2_PROXY_REVERSE_PROXY=true
export OAUTH2_PROXY_COOKIE_SECURE=${OAUTH2_PROXY_COOKIE_SECURE:-true}
export OAUTH2_PROXY_COOKIE_EXPIRE=${OAUTH2_PROXY_COOKIE_EXPIRE:-168h}
export OAUTH2_PROXY_COOKIE_REFRESH=1h
# Stopping a container waits out its stop grace period, and a disk
# prune can take a minute; the gateway's own proxies still time out in 15s.
export OAUTH2_PROXY_UPSTREAM_TIMEOUT=${OAUTH2_PROXY_UPSTREAM_TIMEOUT:-150s}
export OAUTH2_PROXY_SKIP_PROVIDER_BUTTON=true
# Installing the dashboard as an app: the browser fetches the manifest and its
# icons without your login cookie, so these few public files skip the login.
# Nothing else does.
export OAUTH2_PROXY_SKIP_AUTH_ROUTES='^/manifest\.json$,^/assets/(app-icon\.png|logo\.svg)$'
export OAUTH2_PROXY_SILENCE_PING_LOGGING=true

"$BIN_DIR/bridge" & bridge=$!
"$BIN_DIR/glance" --config "$GLANCE_CONFIG" & glance=$!
"$BIN_DIR/gatus" & gatus=$!
"$BIN_DIR/oauth2-proxy" & proxy=$!

trap 'kill $bridge $glance $gatus $proxy 2>/dev/null; exit 0' INT TERM

while kill -0 $bridge 2>/dev/null && kill -0 $glance 2>/dev/null \
   && kill -0 $gatus 2>/dev/null && kill -0 $proxy 2>/dev/null; do
  sleep 2
done
echo "entrypoint: a process exited, shutting down" >&2
kill $bridge $glance $gatus $proxy 2>/dev/null
exit 1
