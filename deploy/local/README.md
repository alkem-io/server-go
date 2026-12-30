# Local stack (`phoenix-local`)

A complete Alkemio system in Docker Compose, independent of every other Alkemio stack on the host. It has its
own Compose project (`phoenix-local`), ports, volumes and network. It runs in one of two modes over the same
data:

| Mode | Core and client-web | Use it for |
|---|---|---|
| **Docker** (`compose.yml`) | containers built from your checkouts | running the system as a whole |
| **Host** (`compose.yml` + `compose.host.yml`) | processes on your machine | a debugger, hot reload, quick Core rebuilds |

Data persists across `down`/`up` and across modes. The stack starts on a fresh database seeded by Core.

Run every command below from the repository root.

## Prerequisites

- Docker with a Compose version that supports the `!override` YAML tag (2.24.4 or later), Bash and `curl`.
- A checkout of the web client next to this repository, in `client-web-phoenix`:

  ```sh
  git clone --branch develop --single-branch https://github.com/alkem-io/client-web.git client-web-phoenix
  ```

  Set `CLIENT_WEB_DIR` for a checkout in another place.
- Host mode only: Go (version from `go.mod`), `openssl`, and the Node.js and pnpm versions client-web needs.

## Docker mode

```sh
docker compose -f deploy/local/compose.yml up -d --build --wait   # first start, or after pulling new code
docker compose -f deploy/local/compose.yml up -d --wait           # later starts
docker compose -f deploy/local/compose.yml down                   # stop, keep the data
docker compose -f deploy/local/compose.yml down --volumes         # stop and delete the data
```

Open http://localhost:3400.

Elasticsearch is opt-in. Add `--profile search` to the `up` and `down` commands, in either mode, to run it.
Without it the rest of the stack works as usual and search is unavailable.

## Host mode

Start the services, then Core and the client in two terminals:

```sh
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml up -d --build --wait
deploy/local/run-core.sh      # terminal 1: Core on :8480 (internal :8443); Ctrl-C stops it
deploy/local/run-client.sh    # terminal 2: client-web with Vite on :3401
```

Open http://localhost:3400. The gateway routes to Core and Vite on the host, so the browser uses one origin
in both modes.

`run-core.sh` builds Core and starts it. Once Core serves, the script starts the file service and registers
`admin@alkem.io`. The file service needs the actors Core seeds, so on a fresh database the first command reports
that `file` exited; `run-core.sh` then starts it.

To run Core from an IDE or debugger instead, give it the environment the script exports.
`deploy/local/run-core.sh --print-env` lists it. In that case start the file service yourself once Core serves:
run the first command again with `file` added at its end.

Stop the services with:

```sh
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml down
```

Run `down` in the current mode before you start the other one.

## Updating

```sh
deploy/local/update.sh           # Docker mode
deploy/local/update.sh --host    # host mode; stop run-core.sh first, start it again afterwards
```

Each run:

1. Pulls this checkout and client-web. Set `UPDATE_PULL=0` to use the checked-out code.
2. Runs the migrator against the database.
3. Rebuilds and starts the stack. In host mode it starts the services and leaves Core and the client to you.

Step 2 applies the numbered migrations the pull added, so the data is kept. It refuses a database whose schema
fingerprint is not a version of this checkout's migration chain, for example one built from a branch whose
migration was later renumbered or changed: the script then reports a fingerprint mismatch and stops without
deleting anything. Replace such a database with:

```sh
deploy/local/update.sh --reset   # fresh seeded stack; deletes every volume: databases, files, NATS, search index
```

`--reset` can be combined with `--host`. Without the script, `down --volumes` followed by a first start gives
the same fresh database.

## Logging in

Log in as `admin@alkem.io`. Its password is the `DEV_ACCOUNT_PASSWORD` entry in `deploy/dev/dev.env`.

Every outgoing email, including password recovery, arrives in the mail inbox at http://localhost:8405.

Social sign-in with Microsoft, GitHub or LinkedIn needs that provider's client secret. Their profiles in
`deploy/dev/kratos/oidc/` carry a placeholder instead, and the provider refuses it (Microsoft answers
`AADSTS7000215: Invalid client secret`). Copy the profile to `<id>.local.json` beside it, for example
`microsoft.local.json`, and set its `client_secret`. The Cleverbase profile holds working fixture credentials and needs
no copy. Git and Docker builds ignore these files; Kratos reads them through its bind mount. Then rebuild and recreate
Kratos. The rebuild matters the first time, because an image built before this change has an entrypoint that ignores
the local profiles:

```sh
docker compose -f deploy/local/compose.yml up -d --no-deps --build --force-recreate kratos                                     # Docker mode
docker compose -f deploy/local/compose.yml -f deploy/local/compose.host.yml up -d --no-deps --build --force-recreate kratos  # host mode
```

## Test data on a fresh database

A fresh database has no space `admin@alkem.io` can manage and no other users. After a first start, or after
`update.sh --reset` started the stack afresh, fill it with:

```sh
deploy/local/seed-test-data.sh                          # a space, 2 members, 1 invitation left to accept by hand
deploy/local/seed-test-data.sh --members 400            # a big space, for load tests
```

It creates a second administrator (`peer-admin@dev.alkem.io`; the two grant each other the platform roles
neither can grant itself), a space (`--space`, default `testspace`) and users `seed-0001@dev.alkem.io` onwards,
who are invited and accept. Every account uses `DEV_ACCOUNT_PASSWORD`. It needs `jq`, and is safe to run again.
The steps and the reasons for them are in `.agents/skills/local-test-data/SKILL.md`.

## Loading a data snapshot

`restore-acc.sh` replaces the stack's data with a QA acceptance snapshot bundle. The bundle is not part of this
repository. The script expects a Git LFS checkout of it in `../acc-bundle`, or in the directory named by
`ACC_BUNDLE_REPO`. It also needs `jq`, `sha256sum` and Git LFS.

```sh
deploy/local/restore-acc.sh           # Docker mode
deploy/local/restore-acc.sh --host    # host mode; stop run-core.sh first
```

Each run:

1. Pulls the newest snapshot. Set `ACC_PULL=0` to use the checked-out one.
2. Verifies its files, checks that its native PostgreSQL sources match this checkout's and that its schema
   fingerprint is a version of this checkout's migration chain.
3. Replaces the Core and Kratos databases and the stored files with the snapshot, moves PostgreSQL's transaction
   counter past the snapshot's transaction IDs (`deploy/advance-xid.sh`), then applies the migrations newer than
   the snapshot.
4. Sets the passwords of the snapshot's preset logins and of `admin@alkem.io`.
5. Starts the stack.

The preset logins are listed by role in `bundle/login.json` of the bundle checkout. They share a generated
password, stored in `${XDG_CACHE_HOME:-~/.cache}/alkemio/phoenix-local/password`. `admin@alkem.io` keeps the
development password. Every other account in the snapshot can use password recovery.

To return to a fresh database, run `down --volumes` and start again.

## Ports

All ports bind to 127.0.0.1. Override any of them with the variable in brackets, using the same value for
every command.

| Port | Service | Mode |
|---|---|---|
| 3400 | gateway: client, GraphQL, login, files (`HTTP_PORT`) | both |
| 8405 | mail inbox (`MAIL_UI_PORT`) | both |
| 55434 | PostgreSQL, user `alkemio`, no password (`POSTGRES_PORT`) | both |
| 54435 | Kratos admin (`KRATOS_ADMIN_PORT`) | both |
| 7443 | LiveKit JWT service, HTTP (`CALLS_PORT`) | both |
| 7980 / 7981 / 7982 | LiveKit signalling / media TCP / media UDP (`LIVEKIT_PORT`, `LIVEKIT_TCP_PORT`, `LIVEKIT_UDP_PORT`) | both |
| 8480 / 8443 | Core public / internal (`CORE_PORT`; internal is fixed) | host |
| 3401 | Vite (`CLIENT_PORT`) | host |
| 54436 | Kratos public (`KRATOS_PUBLIC_PORT`) | host |
| 54437 | Hydra admin (`HYDRA_ADMIN_PORT`) | host |
| 54439 | Hydra public (`HYDRA_PUBLIC_PORT`) | host |
| 54438 | NATS (`NATS_PORT`) | host |
| 56380 | Redis (`REDIS_PORT`) | host |
| 59201 | Elasticsearch, with `--profile search` (`ELASTICSEARCH_PORT`) | host |
| 51026 | SMTP of the mail inbox (`SMTP_PORT`) | host |
| 58444 | file internal (`FILE_INTERNAL_PORT`) | host |
| 4016 | collaboration private listener (`COLLAB_PRIVATE_PORT`) | host |

## What runs

| Service | Role |
|---|---|
| `traefik` | gateway on :3400; routes from `deploy/dev/traefik.yml` |
| `core` | the server: GraphQL, identity and OIDC, the Matrix client API, the seed, the outbox relay. Which routes the gateway admits through Core's internal listener is in the [gateway routing tables](../../docs/architecture.md#gateway-routing) |
| `file` | file storage, previews and WOPI |
| `client` | client-web, branch `develop` |
| `kratos`, `hydra` | identities and passwords; OAuth/OIDC tokens |
| `postgres` | PostgreSQL 18 with the native authorization extension; databases `alkemio`, `kratos`, `hydra` |
| `nats`, `redis` | event stream from the outbox; sessions and shared state |
| `swarmail` | catches every outgoing email: Kratos's and Core's notifications |
| `livekit`, `lk-jwt`, `calls-tls` | calls: the LiveKit media server, the token service that turns a Matrix OpenID token into a LiveKit token, and Caddy, which gives the token service's check of that token an HTTPS Matrix server name |
| `collabora` | office document editing |
| `collaboration` | live whiteboards and memos, built from this checkout |
| `elasticsearch` | search index; only with `--profile search` |
| `postgres-init`, `core-migrate`, `hydra-migrate`, `core-config`, `dev-accounts` | one-shot setup jobs |

## Configuration

Core, file and collaboration read the repository's `alkemio.yml`. Environment variables override it, and this
stack sets its origin and Matrix names that way. To try a setting, edit `alkemio.yml` and restart the three
services, or point `ALKEMIO_CONFIG_PATH` (absolute path) at another file for every command.

See [docs/development.md](../../docs/development.md#configuration) for the configuration rules.

### Calls

Core advertises the JWT service at `http://localhost:7443` (`MATRIX_LIVEKIT_SERVICE_URL`, and
`VITE_APP_LIVEKIT_SERVICE_URL` for client-web). Core accepts a plain HTTP service URL only on `localhost`, and
requires HTTPS anywhere else. `lk-jwt` checks the browser's Matrix OpenID token at `https://<Matrix server name>`.
`calls-tls` answers that request with a certificate of its own, which `lk-jwt` does not verify. The browser never
sees that certificate. No TURN server runs, so calls work on this host only.

## Development only

PostgreSQL trusts every local connection. The signing keys are the fixed development values from
`deploy/dev/dev.env`. Do not expose this stack to a network.
