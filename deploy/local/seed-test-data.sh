#!/usr/bin/env bash
# DEVELOPMENT ONLY. Fills a fresh phoenix-local stack (deploy/local/compose.yml) with test data through the same
# APIs the web client uses: a second administrator, a space, and many users who are members of it.
#
#   deploy/local/seed-test-data.sh                        # the space "testspace": 2 members, 1 invitation pending
#   deploy/local/seed-test-data.sh --members 400          # a big space
#   deploy/local/seed-test-data.sh --members 400 --pending 5 --space bigspace
#
# --members N   users to create (seed-NNNN@dev.alkem.io) and invite to the space (default 3; 0 for none)
# --pending K   leave the last K invitations unanswered, to test accepting one by hand
#               (default 1, or 0 with --members 0)
# --space H     handle of the space (default testspace); an existing space with that handle is reused
#
# Why two administrators: admin@alkem.io is seeded with roles-admin but without license-manager, and nobody may
# grant a platform role to themself. So admin@alkem.io grants the roles to peer-admin@dev.alkem.io, and that
# account grants them back. With license-manager, admin@alkem.io gives its own account the plan that allows a
# space, and creates it.
#
# Members cannot be assigned directly (the member role is entered by join, apply or invite), so every user is
# invited and accepts as themself.
#
# Every account uses DEV_ACCOUNT_PASSWORD from deploy/dev/dev.env. Refuses any non-loopback endpoint.
# The stack's ports are read from HTTP_PORT and KRATOS_ADMIN_PORT, its name from COMPOSE_PROJECT_NAME.
# Needs curl, jq and a running stack. Safe to run again: existing accounts, roles and members are kept.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
fail() { echo "seed-test-data: $*" >&2; exit 1; }
say() { echo "seed-test-data: $*"; }

members=3 pending='' space=testspace
while (($#)); do
  case $1 in
    --members) members=${2:?} && shift 2 ;;
    --pending) pending=${2:?} && shift 2 ;;
    --space) space=${2:?} && shift 2 ;;
    *) fail 'usage: seed-test-data.sh [--members N] [--pending K] [--space HANDLE]' ;;
  esac
done
[[ -n $pending ]] || pending=$((members > 0 ? 1 : 0))
[[ $members =~ ^[0-9]+$ && $pending =~ ^[0-9]+$ ]] || fail '--members and --pending take a number'
((pending <= members)) || fail '--pending cannot exceed --members'
[[ $space =~ ^[a-z0-9-]+$ ]] || fail '--space takes lowercase letters, digits and dashes'

base=http://localhost:${HTTP_PORT:-3400}
kratos=$base/ory/kratos/public
kratos_admin=http://127.0.0.1:${KRATOS_ADMIN_PORT:-54435}
password=$(sed -n 's/^DEV_ACCOUNT_PASSWORD=//p' "$root/deploy/dev/dev.env")
[[ -n $password ]] || fail 'no DEV_ACCOUNT_PASSWORD in deploy/dev/dev.env'
admin=admin@alkem.io
peer=peer-admin@dev.alkem.io
jars=$(mktemp -d)
trap 'rm -rf "$jars"' EXIT
export base kratos kratos_admin password jars

sql() { docker compose -f "$here/compose.yml" exec -T postgres psql -U alkemio -d alkemio -XAt -v ON_ERROR_STOP=1 "$@"; }
user_id() { sql -v email="$1" <<<"SELECT id FROM \"user\" WHERE email = :'email'"; }

# identity <email> <first name>: a verified Kratos identity; Core's capture creates the user from it.
identity() {
  local code
  code=$(curl -sS -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d "$(jq -n \
    --arg e "$1" --arg f "$2" --arg p "$password" '{schema_id: "default",
      traits: {email: $e, name: {first: $f, last: "Seed"}, accepted_terms: true},
      credentials: {password: {config: {password: $p}}},
      verifiable_addresses: [{value: $e, verified: true, via: "email", status: "completed"}]}')" \
    "$kratos_admin/admin/identities")
  [[ $code == 201 || $code == 409 ]] || { echo "seed-test-data: identity $1: HTTP $code" >&2; return 1; }
}

# login <email>: a browser session in $jars/<email>: the Kratos password flow, then the OIDC hand-off that sets
# the platform session cookie GraphQL reads.
login() {
  local jar=$jars/$1 flow csrf
  flow=$(curl -fsS -c "$jar" -b "$jar" -H 'Accept: application/json' "$kratos/self-service/login/browser")
  csrf=$(jq -r '.ui.nodes[] | select(.attributes.name == "csrf_token") | .attributes.value' <<<"$flow")
  curl -sS -o /dev/null -c "$jar" -b "$jar" -H 'Accept: application/json' -H 'Content-Type: application/json' \
    -d "$(jq -n --arg e "$1" --arg p "$password" --arg c "$csrf" \
      '{method: "password", identifier: $e, password: $p, csrf_token: $c}')" \
    "$kratos/self-service/login?flow=$(jq -r .id <<<"$flow")"
  curl -sS -o /dev/null -L --max-redirs 15 -c "$jar" -b "$jar" "$base/api/auth/oidc/login?return_to=/"
}

# gql <email> <query> [variables]: the response body.
gql() {
  local vars=${3:-'{}'}  # not "${3:-{\}}": bash 3.2 (macOS /bin/bash) keeps the backslash
  curl -sS -b "$jars/$1" -H 'Content-Type: application/json' -H "Origin: $base" \
    -d "$(jq -n --arg q "$2" --argjson v "$vars" '{query: $q, variables: $v}')" "$base/graphql"
}

# accept <id|email> <space id>: log in as the user and accept the pending invitation to that space.
accept() {
  local email=${1#*|} pending invitation
  login "$email"
  pending=$(gql "$email" '{ viewer { pageStatus { pendingInvitations { id space { id } } } } }')
  jq -e '(.errors | not) and .data.viewer.pageStatus.pendingInvitations' >/dev/null <<<"$pending" ||
    { echo "seed-test-data: $email could not read its invitations" >&2; return 1; }
  invitation=$(jq -r --arg s "$2" \
    '[.data.viewer.pageStatus.pendingInvitations[] | select(.space.id == $s)][0].id // empty' <<<"$pending")
  [[ -n $invitation ]] || return 0 # nothing pending for this space; the final counts show who is a member
  gql "$email" 'mutation($id: UUID!) { respondToRequest(id: $id, event: "accept") { request { state } } }' \
    "$(jq -n --arg id "$invitation" '{id: $id}')" | jq -e '(.errors | not) and .data.respondToRequest' >/dev/null ||
    { echo "seed-test-data: $email could not accept" >&2; return 1; }
}
export -f identity login gql accept

curl -fs -m 3 -o /dev/null "$base/healthz" || fail "no stack at $base (set HTTP_PORT, start it with deploy/local/update.sh)"

say 'two administrators grant each other the platform roles'
identity "$peer" Peer
for _ in $(seq 30); do peer_id=$(user_id "$peer"); [[ -n $peer_id ]] && break; sleep 1; done
[[ -n ${peer_id:-} ]] || fail "Core did not create $peer"
admin_id=$(user_id "$admin")
[[ -n $admin_id ]] || fail "$admin does not exist: the stack has not finished its first start"
login "$admin"
login "$peer"
grant() { # grant <by> <actor> <role>
  gql "$1" 'mutation($a: UUID!, $r: String!) { setPlatformRole(actor: $a, role: $r, held: true) }' \
    "$(jq -n --arg a "$2" --arg r "$3" '{a: $a, r: $r}')" | jq -e '.data.setPlatformRole' >/dev/null ||
    fail "$1 could not grant $3"
}
for role in roles-admin license-manager resource-admin; do grant "$admin" "$peer_id" "$role"; done
for role in license-manager resource-admin content-full-access; do grant "$peer" "$admin_id" "$role"; done

# A subspace may carry the same handle under another parent: only a top-level space is reused.
space_id=$(sql -v handle="$space" <<<"SELECT e.id FROM entity e JOIN entity p ON p.id = e.parent_id
  WHERE e.entity_type = 'space' AND e.handle = :'handle' AND p.entity_type <> 'space'")
(($(grep -c . <<<"$space_id" || true) <= 1)) || fail "more than one top-level space has the handle $space"
if [[ -z $space_id ]]; then
  say "creating the space $space"
  account=$(gql "$admin" '{ viewer { account { id } } }' | jq -r '.data.viewer.account.id // empty')
  [[ -n $account ]] || fail "$admin has no account"
  plan() { sql -v name="$1" <<<"SELECT id FROM license_plan WHERE name = :'name'"; }
  create() {
    gql "$admin" 'mutation($i: CreateSpaceInput!) { createSpace(input: $i) { node { id } } }' "$(jq -n \
      --arg a "$account" --arg p "$(plan SPACE_LICENSE_FREE)" --arg h "$space" '{i: {account: $a, plan: $p, handle: $h,
        tutorials: true, blueprint: {v: 1, root: "s", labels: [], nodes: [{key: "s", parent: null, type: "space",
          profile: {display_name: ("Test space " + $h), tagline: "seeded test data"}}]}}}')"
  }
  created=$(create)
  if [[ $(jq -r '.errors[0].message // empty' <<<"$created") == 'entitlement unavailable' ]]; then
    gql "$admin" 'mutation($i: PlanAssignInput!) { assignPlan(input: $i) { id } }' "$(jq -n \
      --arg p "$(plan ACCOUNT_LICENSE_PLUS)" --arg t "$account" '{i: {plan: $p, target: $t}}')" |
      jq -e '.data.assignPlan' >/dev/null || fail 'could not assign the account plan'
    created=$(create)
  fi
  space_id=$(jq -r '.data.createSpace.node.id // empty' <<<"$created")
  [[ $(jq -r '.errors[0].message // empty' <<<"$created") != 'entitlement unavailable' ]] ||
    fail "the account of $admin already holds as many spaces as its plan allows: reuse one with --space"
  [[ -n $space_id ]] || fail "could not create the space: $(jq -c '.errors[0].message' <<<"$created")"
fi

((members)) || { say "done. Space $base/$space, no members asked for"; exit 0; }
say "creating $members users"
seq -f 'seed-%04g@dev.alkem.io' 1 "$members" | xargs -P 8 -I{} bash -c 'identity "$1" "${1%%@*}"' _ {}
for _ in $(seq 60); do
  users=$(sql <<<"SELECT id || '|' || email FROM \"user\" WHERE email ~ '^seed-[0-9]{4}@dev\.alkem\.io$' ORDER BY email")
  (($(grep -c . <<<"$users" || true) >= members)) && break
  sleep 1
done
users=$(head -n "$members" <<<"$users")
(($(grep -c . <<<"$users" || true) == members)) || fail 'Core did not create every user'

say 'inviting them to the space'
batches=$(cut -d'|' -f1 <<<"$users" | jq -Rn -c '[inputs] as $ids | range(0; $ids | length; 50) | $ids[.:. + 50]')
[[ -n $batches ]] || fail 'no users to invite'
while read -r batch; do
  invited=$(gql "$admin" 'mutation($r: UUID!, $a: [UUID!]) { invite(resource: $r, input: {actors: $a, roles: ["member"]}) { outcome } }' \
    "$(jq -n --arg r "$space_id" --argjson a "$batch" '{r: $r, a: $a}')")
  # A rerun finds members and open invitations; any other outcome (a role limit, say) leaves a user out.
  jq -e '.data.invite | type == "array" and all(.[]; .outcome | IN("SENT", "ALREADY_MEMBER", "ALREADY_INVITED"))' \
    >/dev/null <<<"$invited" || fail "could not invite every user: $(jq -c '[.data.invite[]?.outcome] | unique' <<<"$invited")"
done <<<"$batches"

say "accepting as $((members - pending)) users"
head -n $((members - pending)) <<<"$users" | xargs -P 6 -I{} bash -c 'accept "$1" "$2"' _ {} "$space_id" ||
  fail 'not every user could accept'

# The counts are read back, not assumed: a user who was already a member gets no new invitation.
vars=$(jq -n --arg r "$space_id" '{r: $r}')
holders=$(gql "$admin" 'query($r: UUID!) { rolePolicies(resource: $r) { role actorType holders } }' "$vars" |
  jq -er '.data.rolePolicies[] | select(.role == "member" and .actorType == "user") | .holders') ||
  fail 'could not read the member count'
open=$(gql "$admin" 'query($r: UUID!) { requests(resource: $r, state: INVITED, first: 500) { edges { node { id } } pageInfo { hasNextPage } } }' "$vars" |
  jq -er '.data.requests // empty | "\(.edges | length)\(if .pageInfo.hasNextPage then "+" else "" end)"') ||
  fail 'could not read the pending invitations'
say "done. Space $base/$space has $holders members and $open pending invitations"
