#!/usr/bin/env bash
# DEVELOPMENT ONLY (like legacy dev-seed-roles): waits for core,
# then registers admin@alkem.io and the extra bootstrap users of the development configuration through Kratos
# self-service registration and confirms each address through the self-service verification flow (mail read from
# the development mail catcher). Core capture links each verified address to its existing bootstrap user.
# An existing identity is left as it is. Refuses any non-loopback endpoint.
set -euo pipefail
fail() { echo "dev-accounts: $*" >&2; exit 1; }

for url in "$CORE_URL" "$KRATOS_PUBLIC_URL" "$MAIL_API_URL"; do
  host=$(sed -E 's#^[a-z]+://(\[[^]]*\]|[^:/]*).*#\1#' <<<"$url")
  case "$host" in localhost | 127.0.0.1 | '[::1]') ;; *) fail "refusing non-loopback endpoint $url" ;; esac
done

deadline=$((SECONDS + WAIT_SECONDS))
until curl -fs -m 3 -o /dev/null "$CORE_URL/healthz"; do
  [ "$SECONDS" -lt "$deadline" ] || fail "core not serving at $CORE_URL after ${WAIT_SECONDS}s"
  sleep 2
done

verify() {
  local email=$1 link vflow token
  link=$(curl -fsSG "$MAIL_API_URL/api/v1/inboxes/default/await" \
    --data-urlencode "to=$email" --data-urlencode 'timeout_ms=20000' |
    jq -er 'first(.emails[].links[] | select(contains("/self-service/verification?")))') ||
    fail "no verification link in the mail for $email"
  [[ $link =~ [\?\&]flow=([a-f0-9-]+) ]] || fail "no flow in verification link for $email"
  vflow=${BASH_REMATCH[1]}
  [[ $link =~ [\?\&]token=([A-Za-z0-9]+) ]] || fail "no token in verification link for $email"
  token=${BASH_REMATCH[1]}
  curl -sS -H 'Content-Type: application/json' -H 'Accept: application/json' \
    -d "$(jq -n --arg t "$token" '{method: "link", token: $t}')" \
    "$KRATOS_PUBLIC_URL/self-service/verification?flow=$vflow" |
    jq -e '.state == "passed_challenge"' >/dev/null || fail "verification of $email did not pass"
}

register() {
  local email=$1 first=$2 last=$3 flow response
  flow=$(curl -fsS "$KRATOS_PUBLIC_URL/self-service/registration/api" | jq -er .id)
  response=$(curl -sS -H 'Content-Type: application/json' -H 'Accept: application/json' \
    -d "$(jq -n --arg e "$email" --arg f "$first" --arg l "$last" --arg p "$DEV_ACCOUNT_PASSWORD" \
      '{method: "password", password: $p, traits: {email: $e, name: {first: $f, last: $l}, accepted_terms: true}}')" \
    "$KRATOS_PUBLIC_URL/self-service/registration?flow=$flow")
  if jq -e '.identity.id' >/dev/null <<<"$response"; then
    verify "$email"
    echo "dev-accounts: $email registered and verified"
  elif jq -e '[.. | objects | select(.id? == 4000007)] | length > 0' >/dev/null <<<"$response"; then
    echo "dev-accounts: $email already has an identity"
  else
    fail "registration of $email failed: $(jq -c '.ui.messages // .error // .' <<<"$response")"
  fi
}

# admin@alkem.io with its names from db/seed/platform/bootstrap/users.tsv:2.
register admin@alkem.io admin alkemio
while IFS=$'\t' read -r email first last; do
  register "$email" "$first" "$last"
done < <(jq -r '.[] | [.email, .first_name, .last_name] | @tsv' /bootstrap-users.json)
