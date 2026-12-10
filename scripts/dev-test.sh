#!/usr/bin/env bash
# Runs `go test -race -count=1` with the given arguments against the development stack's PostgreSQL and NATS
# (deploy/dev), without `make dev-up` and without exporting anything by hand:
#   scripts/dev-test.sh ./internal/app/...
#   scripts/dev-test.sh -run '^TestInvite' ./internal/app
# PostgreSQL and NATS are started when they are not running; the rest of the stack and a running Core are left alone.
# Each run gets a database of its own, alkemio_test_<time>_<pid>, and a Redis of its own, both removed when the run
# ends: several tests write rows straight into the database DATABASE_URL names, some assert on fixed Redis keys, and
# runs in two terminals or worktrees would otherwise share both with each other and with a running Core. NATS is
# shared. Elasticsearch and the object store are not started or set: for a package that needs them (cmd/core does),
# start the service and export ELASTICSEARCH_URL or FILE_TEST_MINIO_*.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
if (($# == 0)); then
  echo 'usage: scripts/dev-test.sh [go test flags] <packages>' >&2
  exit 2
fi

# Sourced without export: the tests see the three variables below and nothing else of Core's configuration.
# shellcheck source=/dev/null
. deploy/dev/dev.env
run=$(date +%s)_$$
test_db=alkemio_test_$run
redis=alkemio-dev-test-redis-$run
test_url=${DATABASE_URL/\/alkemio\?//$test_db?}
if [[ $test_url == "$DATABASE_URL" ]]; then
  echo "dev-test: DATABASE_URL in deploy/dev/dev.env does not name the alkemio database" >&2
  exit 1
fi

compose() (
  source deploy/dev/load-env.sh
  docker compose --env-file "$env_file" -f deploy/dev/compose.yml "$@"
)
admin() { compose exec -T postgres psql -U "$DEV_DB_USER" -d postgres -X -q -v ON_ERROR_STOP=1 "$@"; }

# Stops the tests before it removes what they use. `go test` is only the driver: the compiled test binary is its
# child and outlives it, so the whole process group is ended and seen to be gone.
tests=
cleanup() {
  if [[ -n $tests ]]; then
    kill -TERM -- "-$tests" 2>/dev/null || true
    for _ in $(seq 50); do
      kill -0 -- "-$tests" 2>/dev/null || break
      sleep 0.2
    done
    kill -KILL -- "-$tests" 2>/dev/null || true
    wait "$tests" 2>/dev/null || true
  fi
  docker rm --force "$redis" >/dev/null 2>&1 || true
  admin -c "DROP DATABASE IF EXISTS $test_db WITH (FORCE)" || true
}
trap cleanup EXIT
trap 'exit 143' TERM INT HUP

# Tried twice: two runs that both find the services down race to create the same containers, and the loser's
# second attempt finds them running.
compose up --detach --wait postgres nats || compose up --detach --wait postgres nats
compose run --detach --name "$redis" --publish 127.0.0.1::6379 redis >/dev/null
for _ in $(seq 50); do
  if docker exec "$redis" redis-cli ping >/dev/null 2>&1; then break; fi
  sleep 0.2
done
redis_addr=$(docker port "$redis" 6379/tcp)
admin -c "CREATE DATABASE $test_db"
go run ./cmd/tools/migrate -database "$test_url" -timeout 5m

# In the background, so that a signal reaches the trap above while the tests run, and under job control, so that
# the tests get a process group of their own, named by this pid.
set -m
DATABASE_URL=$test_url NATS_URL=$NATS_URL REDIS_ADDR=$redis_addr go test -race -count=1 "$@" &
tests=$!
set +m
status=0
wait "$tests" || status=$?
tests=
exit "$status"
