#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

action=${1:-}
case $action in
  up | core | down) ;;
  *) echo 'usage: qa-host.sh up|core|down' >&2; exit 2 ;;
esac

acc_db=${ACC_DB_ROOT:-../acc-db}
if [[ ! -f $acc_db/snapshot-prepare.py ]]; then
  echo 'Clone acc-db next to this repository or set ACC_DB_ROOT to its checkout.' >&2
  exit 1
fi
ACC_DB_ROOT=$(cd "$acc_db" && pwd)
export ACC_DB_ROOT

instance=${DEV_QA_INSTANCE:-local}
if [[ ! $instance =~ ^[a-z0-9][a-z0-9-]{0,19}$ ]]; then
  echo 'Invalid DEV_QA_INSTANCE' >&2
  exit 2
fi
state_dir="${XDG_CACHE_HOME:-$HOME/.cache}/alkemio/acc-db/host-instances"
active="$state_dir/$instance"
if [[ $action == up ]]; then
  QA_MIGRATION_FINGERPRINTS=$(go run ./cmd/tools/migrate -fingerprints)
  export QA_MIGRATION_FINGERPRINTS
  prepared=$(python3 "$ACC_DB_ROOT/snapshot-prepare.py" "${SNAPSHOT:-acc}" "$PWD/migrations/0001_initial.up.sql")
  mkdir -p "$state_dir"
  state_tmp=$(mktemp "$state_dir/$instance.XXXXXX")
  trap 'rm -f -- "$state_tmp"' EXIT
  printf '%s\n' "$prepared" > "$state_tmp"
  if ! ln "$state_tmp" "$active" 2>/dev/null && [[ $(< "$active") != "$prepared" ]]; then
    echo 'Run make dev-qa-down before changing the active QA snapshot.' >&2
    exit 1
  fi
  rm -f -- "$state_tmp"
  trap - EXIT
elif [[ -f $active ]]; then
  prepared=$(< "$active")
elif [[ $action == down ]]; then
  echo 'No active host QA stack.'
  exit
else
  echo 'Run make dev-qa-up before starting Core.' >&2
  exit 1
fi

{
  IFS= read -r QA_BUNDLE_DIR
  IFS= read -r QA_RUNTIME_DIR
  IFS= read -r QA_MIGRATION_SHA256
} <<< "$prepared"
export QA_BUNDLE_DIR QA_RUNTIME_DIR QA_MIGRATION_SHA256
export QA_SNAPSHOT_ID=${QA_RUNTIME_DIR##*/runtime-}
export COMPOSE_PROJECT_NAME="alkemio-qa-host-$QA_SNAPSHOT_ID-$instance"
export DEV_POSTGRES_IMAGE=${DEV_POSTGRES_IMAGE:-"$COMPOSE_PROJECT_NAME-postgres"}
export OIDC_SESSION_COOKIE_NAME=${OIDC_SESSION_COOKIE_NAME:-"alkemio_qa_host_${QA_SNAPSHOT_ID}_${instance//-/_}"}
export MATRIX_SYNC_TOKEN_KEY=${MATRIX_SYNC_TOKEN_KEY:-$(< "$QA_RUNTIME_DIR/matrix-sync-key")}
source deploy/dev/load-env.sh

compose() {
  COMPOSE_PROFILES= docker compose --env-file "$env_file" -f deploy/dev/compose.yml \
    -f "$ACC_DB_ROOT/compose.qa-snapshot.yml" -f deploy/dev/compose.qa-host.yml "$@"
}

case $action in
  up)
    if [[ ${DEV_REUSE_IMAGES:-0} != 1 ]]; then
      if ! docker image inspect "$DEV_POSTGRES_IMAGE" >/dev/null 2>&1; then
        compose build postgres
      fi
      compose build core-upgrade kratos file collaboration dev-accounts
    fi
    # The snapshot is restored first (core-migrate runs acc-db's qa-restore.sh, and does nothing once it has), so that
    # the transaction counter passes the snapshot's IDs before anything writes (docs/development.md,
    # "Restoring a database").
    compose run -T --rm core-migrate
    deploy/advance-xid.sh "$(compose ps -q postgres)"
    compose up --no-build --detach --wait
    compose run -T --rm --no-deps dev-accounts
    printf '%s\n' "Alkemio gateway $PUBLIC_BASE_URL" \
      "Swarmail http://localhost:$DEV_MAIL_UI_PORT" \
      "Login emails in $QA_BUNDLE_DIR/login.json" \
      "Local password in $QA_RUNTIME_DIR/password"
    ;;
  core)
    export BOOTSTRAP_EXTRA_USERS_CONFIG=''
    exec go run ./cmd/core
    ;;
  down)
    compose down
    rm -f -- "$active"
    ;;
esac
