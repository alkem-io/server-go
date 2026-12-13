#!/usr/bin/env bash
# Builds and runs Core on the host against the host-mode stack (deploy/local/compose.host.yml). Ctrl-C stops it.
# To run Core from an IDE or debugger instead, use the environment this script exports (`--print-env` lists it).
# Once Core serves, the file service is started and admin@alkem.io is registered if it has no identity yet
# (deploy/dev/dev-accounts.sh).
set -euo pipefail
cd "$(dirname "$0")/../.."
state=${XDG_CACHE_HOME:-$HOME/.cache}/alkemio/phoenix-local
origin=http://localhost:${HTTP_PORT:-3400}
db=postgres://alkemio@127.0.0.1:${POSTGRES_PORT:-55434}
redis_port=${REDIS_PORT:-56380}  # read before dev.env, which sets its own REDIS_PORT
elasticsearch_url=${ELASTICSEARCH_URL:-http://127.0.0.1:${ELASTICSEARCH_PORT:-59201}}

set -a
. deploy/dev/dev.env  # fixed development signing keys and Core settings; URLs overridden below
. deploy/dev/oidc.env
ALKEMIO_CONFIG_PATH=${ALKEMIO_CONFIG_PATH:-$PWD/alkemio.yml}
PORT=${CORE_PORT:-8480}
CORE_INTERNAL_ADDRESS=:8443
PUBLIC_BASE_URL=$origin
CORS_ALLOWED_ORIGINS=$origin
DATABASE_URL=$db/alkemio?sslmode=disable
KRATOS_CAPTURE_DATABASE_URL=$db/kratos?sslmode=disable
NATS_URL=nats://127.0.0.1:${NATS_PORT:-54438}
REDIS_HOST=127.0.0.1
REDIS_PORT=$redis_port
ELASTICSEARCH_URL=$elasticsearch_url
OIDC_SESSION_COOKIE_NAME=phoenix_local_session
OIDC_WEB_REDIRECT_URI=$origin/api/auth/oidc/callback
HYDRA_ADMIN_URL=http://127.0.0.1:${HYDRA_ADMIN_PORT:-54437}
HYDRA_PUBLIC_INTERNAL_URL=http://127.0.0.1:${HYDRA_PUBLIC_PORT:-54439}
HYDRA_ISSUER_URL=$origin/hydra/
HYDRA_JWKS_URL=$origin/hydra/.well-known/jwks.json
OIDC_ISSUER=$origin/hydra/
KRATOS_PUBLIC_BASE_URL=$origin/ory/kratos/public
AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER=http://127.0.0.1:${KRATOS_PUBLIC_PORT:-54436}
AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER=http://127.0.0.1:${KRATOS_ADMIN_PORT:-54435}
MATRIX_SERVER_NAME=${origin#http://}
MATRIX_HOMESERVER_URL=$origin
MATRIX_LIVEKIT_SERVICE_URL=http://localhost:${CALLS_PORT:-7443}
FILE_INTERNAL_URL=http://127.0.0.1:${FILE_INTERNAL_PORT:-58444}
COLLAB_EDIT_URL=http://127.0.0.1:${COLLAB_PRIVATE_PORT:-4016}
EMAIL_SMTP_HOST=127.0.0.1
EMAIL_SMTP_PORT=${SMTP_PORT:-51026}
EMAIL_FROM=noreply@alkem.io
BOOTSTRAP_EXTRA_USERS_CONFIG=
set +a
mkdir -p "$state"
[[ -s $state/matrix-sync-key ]] || (umask 077; head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$state/matrix-sync-key")
# Web push key: Core needs a sender for the active push channel. Both halves are derived from vapid.pem on every run.
if [[ ! -s $state/vapid.pem ]]; then
  (umask 077; openssl ecparam -name prime256v1 -genkey -noout -out "$state/vapid.pem.new")
  mv "$state/vapid.pem.new" "$state/vapid.pem"
fi
b64url() { base64 -w0 | tr '+/' '-_' | tr -d '='; }
MATRIX_SYNC_TOKEN_KEY=$(< "$state/matrix-sync-key")
VAPID_PRIVATE_KEY=$(openssl ec -in "$state/vapid.pem" -outform DER 2>/dev/null | tail -c +8 | head -c 32 | b64url)
VAPID_SUBJECT=mailto:noreply@alkem.io
# replaces only that key of alkemio.yml
PUBLIC_CONFIG="{\"vapidPublicKey\":\"$(openssl ec -in "$state/vapid.pem" -pubout -outform DER 2>/dev/null | tail -c 65 | b64url)\"}"
export MATRIX_SYNC_TOKEN_KEY VAPID_PRIVATE_KEY VAPID_SUBJECT PUBLIC_CONFIG

if [[ ${1:-} == --print-env ]]; then
  printf 'KRATOS_OIDC_ENABLED_PROVIDERS=%s\n' "$KRATOS_OIDC_ENABLED_PROVIDERS"
  env | grep -E '^(ALKEMIO_CONFIG_PATH|PORT|CORE_INTERNAL_ADDRESS|PUBLIC_BASE_URL|CORS_ALLOWED_ORIGINS|DATABASE_URL|KRATOS_CAPTURE_DATABASE_URL|NATS_URL|REDIS_HOST|REDIS_PORT|ELASTICSEARCH_URL|OIDC_|HYDRA_|KRATOS_PUBLIC_BASE_URL|AUTH_ORY_|MATRIX_SERVER_NAME|MATRIX_HOMESERVER_URL|MATRIX_LIVEKIT_SERVICE_URL|FILE_INTERNAL_URL|COLLAB_EDIT_URL|EMAIL_SMTP_HOST|EMAIL_SMTP_PORT|EMAIL_FROM|BOOTSTRAP_EXTRA_USERS_CONFIG)=' | sort
  echo '(plus every variable of deploy/dev/dev.env, MATRIX_SYNC_TOKEN_KEY, VAPID_PRIVATE_KEY, VAPID_SUBJECT and PUBLIC_CONFIG)'
  exit
fi

# The gateway and Hydra use the same OIDC container in both local modes.
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml up -d --wait oidc-service
go build -o "$state/core" ./cmd/core
"$state/core" &
core=$!
trap 'kill "$core" 2>/dev/null' INT TERM EXIT
until curl -fs -m 2 -o /dev/null "http://127.0.0.1:$PORT/healthz"; do
  kill -0 "$core" 2>/dev/null || { wait "$core"; exit; }
  sleep 1
done
# File needs the actors Core seeds, so on a fresh database it cannot start with the other services.
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml up -d --wait --no-deps file 2>&1 |
  sed -u 's/^/[file] /' || echo '[file] did not start; Core keeps running' >&2
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml run --rm -T --no-deps dev-accounts 2>&1 |
  sed -u 's/^/[dev-accounts] /' || echo '[dev-accounts] admin registration failed; Core keeps running' >&2
wait "$core"
