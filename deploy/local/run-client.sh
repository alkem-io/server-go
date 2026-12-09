#!/usr/bin/env bash
# Runs client-web (branch develop) with Vite on the host for the host-mode stack (deploy/local/compose.host.yml).
# The browser uses the gateway, http://localhost:3400, which routes the client paths here.
set -euo pipefail
cd "${CLIENT_WEB_DIR:-$(dirname "$0")/../../../client-web-phoenix}"
origin=http://localhost:${HTTP_PORT:-3400}
pnpm install --frozen-lockfile
VITE_APP_ALKEMIO_DOMAIN=$origin VITE_APP_MATRIX_HOMESERVER_URL=$origin \
  VITE_APP_LIVEKIT_SERVICE_URL=http://localhost:${CALLS_PORT:-7443} \
  exec pnpm start --port "${CLIENT_PORT:-3401}" --strictPort
