---
name: local-test-data
description: Fill a fresh local stack (deploy/local) with test data - a second administrator, a space and many member users - through the same APIs the web client uses. Use right after creating a database from scratch (a first start, or update.sh --reset replacing it), or when a test needs a big space, many members or a pending invitation.
---

# Local test data

A fresh database has `admin@alkem.io`, a few seeded spaces it cannot manage, and nothing to test with. One
script fills it:

```sh
docker compose -f deploy/local/compose.yml --profile '*' down --volumes   # delete the local data
deploy/local/update.sh                                                    # first start: a fresh seeded database
deploy/local/seed-test-data.sh                                            # then the test data
```

`update.sh` migrates the existing database forward and keeps its data. `update.sh --reset` acts only when the
migrator refuses the database (a fingerprint mismatch, for example after a branch's migration changed), and then
removes **every** volume of the stack (the databases, stored files, NATS and the search index) and starts fresh;
seed again after that.

Run the seed command after every fresh database. It is safe to run again: accounts, roles and members that
exist are kept.

| Option | Default | Meaning |
|---|---|---|
| `--members N` | 3 | users `seed-0001@dev.alkem.io` … created and invited to the space; 0 for none |
| `--pending K` | 1 (0 with `--members 0`) | the last K invitations stay unanswered, to accept one by hand |
| `--space H` | `testspace` | handle of the space; an existing one is reused |

A stack on other ports or under another project name: set `HTTP_PORT`, `KRATOS_ADMIN_PORT` and
`COMPOSE_PROJECT_NAME`, as for the other scripts in `deploy/local`.

Every account's password is `DEV_ACCOUNT_PASSWORD` in `deploy/dev/dev.env`. The result is at
`http://localhost:<HTTP_PORT>/<space handle>`.

## What the script does, and why in that order

1. **Two administrators grant each other platform roles.** `admin@alkem.io` is seeded with `roles-admin`,
   `operations-admin`, `users-admin` and `settings-admin` (`db/seed/platform/bootstrap/users.tsv`). It has no
   `license-manager`, and nobody may grant a platform role to themself. So the script creates
   `peer-admin@dev.alkem.io`, `admin` grants it `roles-admin`, `license-manager` and `resource-admin`, and the
   peer grants `admin` `license-manager`, `resource-admin` and `content-full-access`
   (`Mutation.setPlatformRole`). Do the same by hand whenever one account lacks a role: grant from the other.
2. **A space.** A new account cannot hold a space (`createSpace` answers `entitlement unavailable`). With
   `license-manager`, `admin` assigns `ACCOUNT_LICENSE_PLUS` to its own account (`Mutation.assignPlan`), then
   creates the space on `SPACE_LICENSE_FREE` with tutorial callouts, which gives it comment rooms.
   The plan allows three spaces per account: for a fourth, reuse one with `--space`.
3. **Users.** A verified identity created through the Kratos admin API is enough: Core's identity capture
   creates the user, its account and its profile within a second or two.
4. **Members.** The `member` role is entered by join, apply or invite (`Query.rolePolicies`), so
   `Mutation.setRoles` refuses a direct assignment with `forbidden`. The script invites in batches of 50
   (`Mutation.invite`), then logs in as each user and accepts
   (`viewer.pageStatus.pendingInvitations`, `Mutation.respondToRequest` with `accept`).

## Calling the APIs yourself

- GraphQL is at `/graphql`; `/api/private/graphql` is the same handler. It accepts the platform session cookie
  or a Hydra access token as `Authorization: Bearer`; a bearer that does not verify is refused (`401`), and a
  request with neither is anonymous. For the cookie, log in with the Kratos **browser** flow and a cookie jar,
  then follow `/api/auth/oidc/login?returnTo=/` with the same jar. `login` in the script does exactly this.
- A refusal reads `not found` when the caller may not see the target and `forbidden` when it may see it but
  not act on it. Neither means the id is wrong.
- Both paths answer introspection. GraphiQL at `/api/private/graphiql` needs a signed-in session. There is no
  public GraphQL endpoint: a request the gateway forwards under `/api/public` gets `501`. The schema is also in `internal/adapter/graphql/schema/*.graphql`.
- Matrix routes (`/_matrix/client/v3/…`) use the same cookie plus the header `X-Alkemio-Client: web`. The rooms
  of a space are entities below it:
  walk `entity.parent_id` from the space and join `room`.

## Limits

- Development only. The script talks to loopback addresses and refuses to run without a stack on
  `localhost`.
- It measures nothing. For load, hold `/sync` long-polls as the seeded users and post messages; watch
  `docker stats` for the `core` and `postgres` containers.
