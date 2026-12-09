#!/usr/bin/env bash
# Starts a container on the job container's network under a network alias, for services whose command must be
# overridden (GitHub service containers cannot set one). Run from inside a container job.
#   sidecar.sh <alias> <docker run arguments: options, image, command...>
set -euo pipefail
alias=$1
shift
job=$(sed -nE 's@.*/containers/([0-9a-f]{64})/hostname .*@\1@p' /proc/self/mountinfo)
test -n "$job"
network=$(docker inspect --format '{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}' "$job")
docker run --detach --rm --name "sidecar-$alias-$job" --network "$network" --network-alias "$alias" "$@" >/dev/null
echo "sidecar: $alias on $network"
