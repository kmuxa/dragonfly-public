#!/bin/sh
set -eu

# Match dashboard defaults while allowing host environment overrides, including blanks.
while IFS='=' read -r k v; do
  case "$k" in ''|'#'*) continue ;; esac
  eval "export $k=\"\${$k-$v}\""
done < /app/config/defaults.env

export MONITORING_CONFIG="${MONITORING_CONFIG:-/app/config/monitoring.json}"
umask 077
mkdir -p /generated
cp /app/config/gatus.yml /generated/providers.yml
cp /app/config/gatus-runtime.yml /generated/runtime.yml
exec /app/bridge -gatus-config /generated/deployments.yml
