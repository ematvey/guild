#!/usr/bin/env bash
# Run the full automated Chromium E2E browser test suite against the built
# Work client (client/dist), Control Center (controlcenter/dist), and real Go
# server + embedded PostgreSQL + mock OIDC/A2A/K8s/MCP backends.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v agent-browser >/dev/null 2>&1; then
  echo "ERROR: agent-browser is required to run the browser E2E suite" >&2
  exit 1
fi

if [[ "${GUILD_SKIP_WEB_BUILD:-0}" != "1" ]]; then
  echo "==> Building Work client and Control Center bundles..."
  npm run build --workspace client
  npm run build:control
fi

echo "==> Running full Chromium E2E browser test suite..."
cd "$ROOT/server"
GUILD_BROWSER_E2E=1 go test -v -count=1 -timeout 10m ./internal/httpapi -run TestFullAppBrowserSmoke
