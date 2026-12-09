# Source from the repository root.
env_file=deploy/dev/dev.env
set -a
# shellcheck source=/dev/null
. "$env_file"
# shellcheck source=/dev/null
. deploy/dev/oidc.env
set +a

if [[ -z ${MATRIX_SYNC_TOKEN_KEY:-} ]]; then
  key_file=bin/dev-matrix-sync-key
  if [[ ! -s $key_file ]]; then
    mkdir -p bin
    key_tmp=$(mktemp "$key_file.XXXXXX")
    python3 -c 'import secrets; print(secrets.token_hex(32))' > "$key_tmp"
    ln "$key_tmp" "$key_file" 2>/dev/null || [[ -s $key_file ]]
    rm -f "$key_tmp"
  fi
  MATRIX_SYNC_TOKEN_KEY=$(< "$key_file")
fi
export MATRIX_SYNC_TOKEN_KEY

KRATOS_IMAGE=$(python3 -c 'import json; print(json.load(open("internal/identity/kratos-v26.2.0.json"))["provider_image"])')
if [[ -z ${ALKEMIO_CONFIG_PATH:-} ]]; then
  ALKEMIO_CONFIG_PATH="$PWD/alkemio.yml"
  if [[ "$DEV_HTTP_PORT" != 3000 ]]; then
    export MATRIX_SERVER_NAME="${MATRIX_SERVER_NAME-localhost:$DEV_HTTP_PORT}"
    export MATRIX_HOMESERVER_URL="${MATRIX_HOMESERVER_URL-$PUBLIC_BASE_URL}"
  fi
elif [[ "$ALKEMIO_CONFIG_PATH" != /* ]]; then
  ALKEMIO_CONFIG_PATH="$PWD/$ALKEMIO_CONFIG_PATH"
fi
export ALKEMIO_CONFIG_PATH KRATOS_IMAGE PUBLIC_CONFIG
