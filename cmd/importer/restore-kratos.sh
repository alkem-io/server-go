#!/usr/bin/env bash
# Restore a legacy Kratos archive into an empty, offline database selected by libpq.
set -euo pipefail

if [[ ( $# != 2 && $# != 4 ) || -z ${PGDATABASE:-} ]]; then
  echo 'usage: PGDATABASE=... restore-kratos.sh <archive> <sha256> [<legacy-core-dsn-file> <private-receipt>]' >&2
  exit 2
fi
umask 077
work=$(dirname -- "$1")
legacy_dsn=${3:-"$work/source.dsn"}
receipt=${4:-"$work/receipt.json"}
archive=$(mktemp)
trap 'rm -f -- "$archive"' EXIT
cat <"$1" >"$archive"
actual=$(sha256sum <"$archive" | cut -d' ' -f1)
if [[ $actual != "$2" ]]; then
  echo 'Kratos archive checksum differs' >&2
  exit 1
fi

bash "$(dirname -- "$0")/prune-kratos-orphans.sh" --legacy-dsn-file "$legacy_dsn" "$receipt" "$archive"
