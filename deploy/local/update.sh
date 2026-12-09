#!/usr/bin/env bash
# Updates the phoenix-local stack (deploy/local/compose.yml) to the newest code and starts it.
#
#   deploy/local/update.sh                  # all-in-Docker stack (compose.yml)
#   deploy/local/update.sh --host           # host mode (compose.yml + compose.host.yml); stop the host Core first
#   deploy/local/update.sh [--host] --reset # also replace a database the new schema refuses with a fresh seeded one
#
# The schema is one migration that is edited in place, so a pull that changes it leaves a database no migration can
# bring forward. The migrator decides that here; without --reset the script then stops and deletes nothing.
#
# UPDATE_PULL=0    use the checked-out code without pulling this checkout and client-web first
# CLIENT_WEB_DIR   checkout of client-web, branch develop (default ../client-web-phoenix next to this repository)
set -euo pipefail

main() {
  local here root client host=0 reset=0 arg out
  here=$(cd "$(dirname "$0")" && pwd)
  root=$(cd "$here/../.." && pwd)
  client=${CLIENT_WEB_DIR:-$root/../client-web-phoenix}
  fail() { echo "update: $*" >&2; exit 1; }
  local files=(-f "$here/compose.yml")
  for arg; do
    case $arg in
      --host) host=1 ;;
      --reset) reset=1 ;;
      *) fail 'usage: update.sh [--host] [--reset]' ;;
    esac
  done
  ((host)) && files+=(-f "$here/compose.host.yml")
  dc() { docker compose "${files[@]}" "$@"; }
  if ((host)) && curl -fs -m 2 -o /dev/null "http://127.0.0.1:${CORE_PORT:-8480}/healthz"; then
    fail 'stop the host Core (run-core.sh) before updating'
  fi

  if [[ ${UPDATE_PULL:-1} == 1 ]]; then
    echo 'update: pulling the server and client-web'
    git -C "$root" pull --ff-only -q
    git -C "$client" pull --ff-only -q
  fi

  echo 'update: checking the database against the schema'
  dc build core-migrate
  if ! out=$(dc run --rm -T core-migrate 2>&1); then
    printf '%s\n' "$out" >&2
    grep -q 'fingerprint mismatch' <<<"$out" || fail 'the migration failed'
    ((reset)) || fail 'the new schema refuses this database. Run again with --reset for a fresh seeded one, which' \
      'deletes the local data (databases, files, search index), or load the QA snapshot with restore-acc.sh.'
    echo 'update: deleting the local data'
    dc --profile '*' down --volumes
  fi

  echo 'update: building and starting the stack'
  if ((host)); then
    # File needs the actors Core seeds, so on a fresh database it starts only once Core serves: run-core.sh starts it.
    dc up -d --build --wait --scale file=0
    echo 'update: the services are up. Start Core with deploy/local/run-core.sh and the client with deploy/local/run-client.sh'
  else
    dc up -d --build --wait
    echo "update: done. Gateway http://localhost:${HTTP_PORT:-3400}"
  fi
}

main "$@"; exit  # read in full before it runs, so the pull can replace this file
