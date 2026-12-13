#!/usr/bin/env bash
# Stand-alone development start without any data set, like
# legacy's development docker setup: the dependent services with their one-shot initialisers, the migration (which
# also installs the native extension), then core, which provisions the login client and bootstraps initial data,
# and the development accounts. One database role, the admin, for everything. Configuration:
# deploy/dev/dev.env.
#   make dev-up      runs this; Ctrl-C stops core, the services keep running
#   make dev-down    stops and removes this stack's containers
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source deploy/dev/load-env.sh

compose_files=(-f deploy/dev/compose.yml)
if [[ ${1:-} == --containerized ]]; then
  compose_files+=(-f deploy/dev/compose.containerized.yml)
fi
compose() { docker compose --env-file "$env_file" "${compose_files[@]}" "$@"; }

build=--build
if [[ ${DEV_REUSE_IMAGES:-0} == 1 ]]; then
  build=--no-build
fi
if [[ ${1:-} == --containerized ]]; then
  compose up "$build" --detach --wait --remove-orphans
  echo "Alkemio gateway: $PUBLIC_BASE_URL"
  echo "Swarmail: http://localhost:$DEV_MAIL_UI_PORT"
  exit
fi

echo '── 1/5 dependent services and their initialisers'
compose up "$build" --detach --wait --remove-orphans

echo '── 2/5 migration'
make migrate-up MIGRATE_TIMEOUT=5m DATABASE_URL="$DATABASE_URL"
compose up "$build" --detach --wait --no-deps oidc-service

echo '── 3/5 core'
go build -o bin/alkemio-server ./cmd/core
bin/alkemio-server &
core=$!
trap 'kill "$core" 2>/dev/null || true' EXIT

echo '── 4/5 development accounts'
compose run --rm dev-accounts
echo '── 5/5 file and collaboration services, and the signing provider mock'
compose up "$build" --detach --wait --no-deps file collaboration cleverbase-refmock
echo "Alkemio gateway: $PUBLIC_BASE_URL (host client on port $DEV_CLIENT_PORT)"
echo "Swarmail: http://localhost:$DEV_MAIL_UI_PORT"
wait "$core"
