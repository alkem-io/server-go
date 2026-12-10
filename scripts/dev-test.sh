#!/usr/bin/env bash
# Runs `go test -race -count=1` with the given arguments against the development stack's PostgreSQL, NATS and Redis
# (deploy/dev), without `make dev-up` and without exporting anything by hand:
#   scripts/dev-test.sh ./internal/app/...
#   scripts/dev-test.sh -run '^TestInvite' ./internal/app
# The three services are started when they are not running; the rest of the stack and a running Core are left alone.
# Each run gets a database of its own, alkemio_test_<time>_<pid>, dropped when the run ends: several tests write rows
# straight into the database DATABASE_URL names, and runs in two terminals or worktrees share one PostgreSQL. NATS and
# Redis are shared with a running Core and with other runs. Elasticsearch and the object store are not started or set:
# for a package that needs them (cmd/core does), start the service and export ELASTICSEARCH_URL or FILE_TEST_MINIO_*.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
if (($# == 0)); then
  echo 'usage: scripts/dev-test.sh [go test flags] <packages>' >&2
  exit 2
fi

# Sourced without export: the tests see the three variables below and nothing else of Core's configuration.
# shellcheck source=/dev/null
. deploy/dev/dev.env
test_db=alkemio_test_$(date +%s)_$$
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

# Tried twice: two runs that both find the services down race to create the same containers, and the loser's
# second attempt finds them running.
compose up --detach --wait postgres nats redis || compose up --detach --wait postgres nats redis
trap 'admin -c "DROP DATABASE IF EXISTS $test_db WITH (FORCE)" || true' EXIT
admin -c "CREATE DATABASE $test_db"
go run ./cmd/tools/migrate -database "$test_url" -timeout 5m

DATABASE_URL=$test_url NATS_URL=$NATS_URL REDIS_ADDR=127.0.0.1:$DEV_REDIS_PORT \
  go test -race -count=1 "$@"
