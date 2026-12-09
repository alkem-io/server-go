#!/bin/sh
set -eu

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
        printf '%s' "$separator"
        cat "/etc/config/kratos/oidc/$provider.json" || exit 1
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
