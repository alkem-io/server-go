#!/usr/bin/env bash
set -euo pipefail

if [ "$1" = stop ]; then
  if [ -n "${NATIVE_POSTGRES_CONTAINER:-}" ]; then
    docker logs "$NATIVE_POSTGRES_CONTAINER" 2>&1 |
      awk 'tolower($0) ~ /duration:.*(statement:|execute [^:]*:) (create|drop) database/ {print "native-postgres: slow-database " $0}'
    docker rm -fv "$NATIVE_POSTGRES_CONTAINER"
  fi
  exit
fi

database=$1
job=$(sed -nE 's@.*/containers/([0-9a-f]{64})/hostname .*@\1@p' /proc/self/mountinfo)
test -n "$job"
network=$(docker inspect --format '{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}' "$job")
test -n "$network"
docker version --format 'native-postgres: docker-server={{.Server.Version}}'
source_tree=$(git rev-parse HEAD:integration/authz/native)
container="native-postgres-$(cat /proc/sys/kernel/random/uuid)"
image_tag="alkemio-ci-native:$source_tree"
if ! docker image inspect "$image_tag" >/dev/null 2>&1; then
  dockerfile=integration/authz/native/Dockerfile
  base_override=()
  if [ -n "${CI_DOCKERHUB_MIRROR:-}" ]; then
    base=$(awk '$1 == "FROM" && $2 ~ /^postgres:/ { print $2; exit }' "$dockerfile")
    test -n "$base"
    base_override=(--build-context "$base=docker-image://$CI_DOCKERHUB_MIRROR/$base")
  fi
  docker buildx build --load --file "$dockerfile" --tag "$image_tag" "${base_override[@]}" .
fi
image=$(docker image inspect --format '{{.Id}}' "$image_tag")
echo "NATIVE_POSTGRES_CONTAINER=$container" >> "$GITHUB_ENV"
# A cancelled job skips normal steps; the job's PID namespace owns PostgreSQL's lifetime.
docker run --detach --rm --name "$container" --network "$network" --network-alias postgres \
  --pid "container:$job" \
  --env POSTGRES_USER=x --env POSTGRES_PASSWORD=x --env "POSTGRES_DB=$database" \
  --health-cmd 'pg_isready -h 127.0.0.1 -U x' --health-interval 5s --health-timeout 5s --health-retries 10 \
  "$image" postgres -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
    -c log_min_duration_statement=1000 -c max_connections=500
for _ in $(seq 1 60); do
  health=$(docker inspect --format '{{.State.Health.Status}}' "$container")
  if [ "$health" = healthy ]; then
    echo "native-postgres: source-tree=$source_tree image=$image"
    durability=$(docker exec "$container" psql -X -U x -d postgres -Atqc \
      "SELECT current_setting('fsync') || '|' || current_setting('synchronous_commit') || '|' || current_setting('full_page_writes')")
    echo "native-postgres: durability=$durability"
    test "$durability" = 'off|off|off'
    docker exec "$container" sh -ec '
      cat "$(pg_config --sharedir)/extension/authz_v01_native.build"
      sha256sum "$(pg_config --pkglibdir)/algebra_native_v01.so" \
        "$(pg_config --sharedir)/extension/authz_v01_native.control" \
        "$(pg_config --sharedir)/extension/authz_v01_native--0.1.sql" \
        "$(pg_config --sharedir)/extension/authz_v01_native.build"
    '
    exit
  fi
  if [ "$health" = unhealthy ]; then break; fi
  sleep 1
done
docker logs "$container"
echo 'native-postgres: readiness failed' >&2
exit 1
