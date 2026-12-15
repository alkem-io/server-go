#!/bin/sh
set -eu

# A gitignored <id>.local.json beside a profile replaces it, so a developer can add a real client secret.
oidc=${KRATOS_OIDC_PROFILE_DIR:-/etc/config/kratos/oidc}
SELFSERVICE_METHODS_OIDC_CONFIG_PROVIDERS=$(
    IFS=,
    set -f
    separator=
    printf '['
    for provider in ${KRATOS_OIDC_ENABLED_PROVIDERS:-}; do
        provider=$(printf '%s' "$provider" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
        case "$provider" in
            '') continue ;;
            */*) echo 'Kratos provider IDs cannot contain /' >&2; exit 1 ;;
        esac
        profile=$oidc/$provider.json
        [ -f "$oidc/$provider.local.json" ] && profile=$oidc/$provider.local.json
        printf '%s' "$separator"
        cat "$profile" || exit 1
        separator=,
    done
    printf ']'
)
export SELFSERVICE_METHODS_OIDC_CONFIG_PROVIDERS

kratos migrate sql -c /etc/config/kratos/kratos.yml -e --yes
kratos-capture install
kratos-capture verify
unset KRATOS_DATABASE_URL KRATOS_CAPTURE_PASSWORD
exec kratos serve -c /etc/config/kratos/kratos.yml -c /etc/config/kratos-capture/hooks.json --dev --watch-courier
