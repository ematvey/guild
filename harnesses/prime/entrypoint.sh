#!/bin/sh
set -eu
umask 077

prime_dir=/data/prime
export HOME="$prime_dir/home"
export XDG_DATA_HOME="$prime_dir/xdg-data"
export XDG_CONFIG_HOME="$prime_dir/xdg-config"
export XDG_CACHE_HOME="$prime_dir/xdg-cache"
export PRIME_AGENT_CODING_AGENT_DIR="$prime_dir/agent"
export PRIME_AGENT_ALLOW_HTTP=1
export PRIME_AGENT_TELEMETRY=0
mkdir -p "$HOME" "$XDG_DATA_HOME" "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" \
  "$PRIME_AGENT_CODING_AGENT_DIR" /data/workspace

PRIME_A2A_TOKEN="$(head -c 24 /dev/urandom | base64 | tr '+/' '-_')"
export PRIME_A2A_TOKEN
printf '{"kagent":"%s"}\n' "$PRIME_A2A_TOKEN" > "$prime_dir/a2a-clients.json"

exec /usr/local/bin/kagent-prime-harness
