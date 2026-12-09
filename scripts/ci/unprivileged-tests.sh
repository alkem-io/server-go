#!/usr/bin/env bash
set -euo pipefail

socket_gid=$(stat -c '%g' /var/run/docker.sock)
socket_mode=$(stat -c '%a' /var/run/docker.sock)
echo "test Docker socket: gid=$socket_gid mode=$socket_mode"
if (( (8#$socket_mode & 060) != 060 )); then
  echo 'Docker socket must grant group read/write access' >&2
  exit 1
fi
socket_group=$(awk -F: -v gid="$socket_gid" '$3 == gid {print $1; exit}' /etc/group)
if [ -z "$socket_group" ]; then
  socket_group=alkemio-docker
  addgroup -g "$socket_gid" "$socket_group"
fi
adduser -D -h /home/alkemio-test -G "$socket_group" alkemio-test
mkdir -p "$GOCACHE" "$GOMODCACHE"
chown -R alkemio-test "$PWD" "$GOCACHE" "$GOMODCACHE"
su -s /bin/sh alkemio-test -c 'id; docker info --format "test Docker server: {{.ServerVersion}}"'
