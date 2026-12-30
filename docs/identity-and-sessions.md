# Identity and sessions

This page describes how a request to the platform gets an identity: which component authenticates people, how the platform session and bearer tokens work, how the gateway admits a request once and hands the resolved actor to the services behind it, how a provider identity is linked to a user, and how API keys admit programmatic clients. It ends with the configuration that controls all of it.

Authorization (what an admitted actor may do) is a separate subject. This page stops at the point where a request carries a resolved actor.

## Components

| Component | Role |
|---|---|
| Ory Kratos | Owns identities and credentials. Serves the self-service login, registration, recovery, verification and settings flows, including social sign-in and second factors. |
| Ory Hydra | OAuth2 / OpenID Connect server. Issues the authorization codes, ID tokens, JWT access tokens and refresh tokens. It delegates login, consent and logout decisions to core. |
| `cmd/core` | Serves the browser session endpoints, Hydra's login, consent and logout challenges, Hydra's token hook, the client registration endpoint, the gateway admission endpoints and the MCP endpoint. Stores sessions in Redis and the identity link in PostgreSQL. |
| Redis | Holds session records, one-time native-app handoffs and login attempt counters. |
| Traefik | The gateway. Routes public paths and calls core's ForwardAuth endpoints before forwarding to core's private GraphQL mount, `cmd/file` and `cmd/collaboration`. |
| `cmd/file`, `cmd/collaboration` | Read the actor the gateway resolved from a request header. They do not validate cookies or tokens themselves. |
| `cmd/kratos-capture` | Installs and verifies the change-capture triggers in the Kratos database that core reads to keep its user records in step with Kratos. |

The development stack in `deploy/dev/compose.yml` runs Kratos and Hydra at version v26.2.0 and wires them as described below. The gateway routes are in `deploy/dev/traefik.yml`.

## Kratos: identities, login and registration

Kratos is the only place credentials live. Core never sees a password.

The development configuration (`deploy/dev/kratos/kratos.yml`) enables these methods: password, link (recovery and verification by email), OIDC (social sign-in), passkey, TOTP, lookup secrets (recovery codes) and WebAuthn as a second factor. The identity schema (`deploy/dev/kratos/identity.schema.json`) has four traits: `email` (required, the login identifier, verified and recovered by email), `name.first` and `name.last` (required, at most 64 and 63 characters), `accepted_terms` (required) and `picture`.

The browser reaches Kratos through the gateway under `/ory/kratos/public/`. Kratos redirects to the web client's own pages for login, registration, recovery, verification, settings and errors; the URLs are set by environment variables on the Kratos container in `deploy/dev/compose.yml`.

### Social sign-in providers

Each provider is a JSON profile in `deploy/dev/kratos/oidc/` with a Jsonnet claims mapper beside it. The repository ships profiles for LinkedIn, Microsoft, GitHub and Cleverbase. One setting, `KRATOS_OIDC_ENABLED_PROVIDERS`, selects the enabled set for both sides:

- The Kratos entrypoint (`deploy/poc/kratos-entrypoint.sh`) concatenates the named profiles into Kratos's provider list at start. When `<id>.local.json` exists beside a profile, it is used instead.
- Core reads the same list so that it can report which providers an account is linked to. Core refuses to start when the setting is absent; an empty value enables no providers.

### Login attempt limiting

The gateway routes `POST /ory/kratos/public/self-service/login` to core rather than to Kratos. Core counts the attempt in Redis by login identifier and by client address, then proxies the request to Kratos (`cmd/core/identity_login_backoff.go`, `internal/app/identity_service_backoff.go`). Each counter lasts 120 seconds from its first attempt. More than 10 attempts for an identifier or more than 20 from an address are refused with the remaining wait time. A Kratos web hook after a successful password login (`deploy/dev/kratos/hooks.json`) calls core's internal listener to reset the counters. When the counters cannot be reached, the attempt goes to Kratos unchanged.

The same hook file requires a verified address before a password or passkey login completes.

## Hydra: OAuth2 and OIDC

Hydra issues every token the platform accepts. It is configured to use JWT access tokens, to enforce PKCE for public clients, and to allow the top-level claims `email`, `email_verified`, `given_name`, `family_name` and `alkemio_actor_id`. Its login, consent and logout URLs and its token hook URL point at core.

### Core-managed clients

Core declares its web and Matrix clients with an `oidc.client` setting paired with an `oidc.consent` rule. The declarations come from `db/seed/attributes/attribute_type.tsv` and `internal/adapter/postgres/oidc_clients.go`. A row fixes the client's name, redirect URIs, grant and response types, scope, audience, token lifespans and the claims it receives. Deployment-specific values in a row are written as `{{placeholder}}` and filled from configuration at read time.

| Client | Admission | Purpose | Claims |
|---|---|---|---|
| `alkemio-web-go` | Provisioned at startup | The browser session client core itself uses | `alkemio_actor_id`, `email`, `email_verified` |
| `element-web` | Provisioned at startup, only when `ELEMENT_WEB_PUBLIC_URL` is set | A self-hosted Element Web | none |
| `alkemio-messenger` | Provisioned at startup | The Alkemio Messenger native app: one sign-in whose token works on both the Matrix client API and GraphQL | `alkemio_actor_id`, `email`, `email_verified` |
| `element-classic-android` | Provisioned at startup | The Matrix SSO login bridge for every Element Classic client (Web, Desktop, iOS, Android) | none |
| `matrix-client` | Template, never a Hydra client | The policy every registered Matrix client gets: scope, audience, token lifespans and the `matrix-device` consent rule | none |

At startup core creates each provisioned client in Hydra when it is missing and compares it with its declaration when it exists. A client in Hydra that differs from its declaration stops startup; it is never adopted (`internal/app/oidc_clients.go`).

Matrix clients register themselves (RFC 7591, MSC2966) with any metadata; no app, platform, version or redirect host is listed. Identical metadata names one Hydra client, whose id is the metadata's digest, so every install of an app shares it and retries do not multiply clients. Core resolves such a client, and any client a former per-app row created, from Hydra by its core policy marker and applies the `matrix-client` template. Every authorization by a registered client shows a sign-in consent screen naming the client, its homepage and where the browser returns; Continue grants one device and the Matrix audience, Cancel returns `access_denied` and grants nothing. The consent is never remembered. First-party clients keep their flow without the screen, except a declared native client whose row sets `consent_page`: `alkemio-messenger` gets the same screen on every sign-in, because another app can claim its custom redirect scheme.

The Matrix clients share the `matrix-device` consent rule: a grant must contain the Matrix API scope and exactly one device scope, and the device is recorded as a grant family that can be listed and revoked. `offline_access` is granted without being requested; any other requested scope is refused. Matrix clients receive no identity claims, with one exception: `alkemio-messenger`, Alkemio's own messenger, also gets the `alkemio-web` audience and the actor claims, so its access token is admitted as a bearer on GraphQL as well. Its row carries its own copy of the declaration schema that allows this; every other row keeps the rule. A Matrix logout revokes the device and its refresh token; an access token already issued stays valid on GraphQL until it expires (10 minutes).

### Deployment-managed clients

Deployments register their clients with Hydra. Core resolves them through Hydra’s private admin API and uses the scopes and audience of the Hydra consent request. Consent supplies the identity profile and includes the actor ID only when the request includes the `alkemio` scope.

### Core's OIDC endpoints

All are registered in `internal/adapter/http/router.go`.

| Endpoint | Caller | Behaviour |
|---|---|---|
| `GET /api/oidc/login` | Browser, redirected by Hydra | Reads the browser's Kratos session through Kratos's `sessions/whoami`. With a live session it accepts the login challenge with the Kratos identity as subject and the methods actually used as `amr`. Without one it redirects to the Kratos login flow, which returns here. When Kratos answers that the session still owes its second factor, the redirect asks the login flow for the second step (`aal=aal2`); otherwise the second step is not requested. |
| `GET /api/oidc/consent` | Browser, redirected by Hydra | Applies the declared rule for Core’s clients and accepts the Hydra grant for deployment-managed clients. For a registered Matrix client, and for a declared client with `consent_page`, it shows the sign-in consent screen instead. |
| `POST /api/oidc/consent` | Browser, from the consent screen | Continue applies the declared rule; Cancel rejects the consent with `access_denied`. |
| `GET /api/oidc/logout` | Browser, redirected by Hydra | Accepts the logout challenge. |
| `POST /api/oidc/register` | Any Matrix client | Open dynamic client registration. Refused only: a confidential client (`token_endpoint_auth_method` other than `none`), grant or response types the template lacks, and URIs that do not parse as absolute URIs, carry credentials, or (redirects) a fragment. Unknown fields are ignored. Identical metadata returns the same client id. |
| `POST /api/oidc/hook` | Hydra | Token hook, called on code exchange and on refresh. |
| `POST /api/oidc/revoke` | An OAuth2 client, through the gateway | Token revocation (see [Token revocation](#token-revocation)). Mounted when `HYDRA_PUBLIC_INTERNAL_URL` is set. |
| `GET /_matrix/client/v1/auth_metadata` | Matrix clients | OAuth2 discovery metadata for Matrix clients. |

Consent for a client that receives `alkemio_actor_id` requires the Kratos identity to be linked to an actor. Login for Core’s web client and for the Matrix device clients also admits the linked actor (see [Linking an identity to a user](#linking-an-identity-to-a-user) and [Admission](#admission)). Every grant carries the original sign-in instant in its access token (`alkemio_authenticated_at`).

The token hook answers `204` to keep the token's claims, `200` with replacement claims, or `403` to deny the exchange. On refresh it verifies the Hydra registration. Core’s clients must still match their declaration and consent rule. A grant that carries an actor ID or a Matrix device, and any grant of a deployment-managed client whose subject is linked to an actor, also requires current actor admission at its original sign-in instant. If the linked actor has changed, the hook reissues the claims with the current actor ID.

The gateway does not route `/api/oidc/hook` from the public side. Hydra calls it directly on the private network.

A login or consent challenge that Hydra no longer has — unknown, already handled or expired — redirects the browser to the sign-in screen (`/login?app_signin=failed`), where the person can start again (`internal/adapter/hydra/admin.go`, `internal/adapter/http/oidc_provider_handlers.go`). A logout challenge is not treated this way: an unknown one answers `400 invalid_challenge`. A provider failure answers `503`.

### Token revocation

The gateway sends `POST /hydra/oauth2/revoke` to core's `/api/oidc/revoke` instead of to Hydra (`deploy/dev/traefik.yml`, `internal/adapter/http/oidc_revocation.go`). Core forwards the request to Hydra's revocation endpoint at `HYDRA_PUBLIC_INTERNAL_URL`, with one exception. When Matrix is configured and the request is a public-client form request (`client_id` and `token`, no `Authorization` header) for a live access or refresh token of a Matrix device grant, core revokes the whole device instead (`internal/app/oidc_matrix_revocation.go`):

1. It introspects the token and finds the device grant it belongs to.
2. It enqueues `identity.matrix_device.revoke.v1` for the device's actor, so that the revocation is retried by the `matrix-device-revocation` consumer if the next step fails.
3. It deletes the grant family at Hydra and, once that is confirmed, marks the device's grant revoked.

A request that does not match — another client, an inactive token, a confidential client — is forwarded to Hydra unchanged. A failure in the Matrix path answers `503 temporarily_unavailable`.

## The platform session

A browser does not hold tokens. Core acts as a backend-for-frontend: it runs the authorization code flow against Hydra, keeps the tokens in Redis, and gives the browser an opaque, signed session reference.

### Session endpoints

| Endpoint | Behaviour |
|---|---|
| `GET /api/auth/oidc/login` | Starts the flow. Generates state, nonce and a PKCE verifier, stores them with the validated `returnTo` path in a short-lived signed cookie, and redirects to Hydra. |
| `GET /api/auth/oidc/callback` | Verifies state, exchanges the code, verifies the ID token and nonce, creates a session under a newly generated id, sets the session cookie and redirects to `returnTo`. |
| `GET /api/auth/oidc/refresh` | Rotates the Hydra tokens of the current session. Returns `204` on success. |
| `GET /api/auth/oidc/id-token-hint` | Returns the session's ID token and whether a second factor is currently required. The web client uses the status code as its signed-in probe. An expected unauthenticated 401 has a request completion record without a failure log. Service errors still produce failure logs. |
| `GET /api/auth/oidc/logout` | Destroys the session, clears the cookie, revokes the refresh token at Hydra and redirects to Hydra's end-session endpoint. When there is no live session to end (no cookie, a cookie whose signature does not verify, or a session already ended), it clears any cookie and answers by request mode: a page navigation (`Sec-Fetch-Mode: navigate`) is redirected to the web client's sign-out page, any other request gets `204`. |
| `GET /oidc/end_session`, `GET /v1/oidc/end_session` | Requires an ID-token hint and delegates provider logout to Hydra. The platform web client must use `/api/auth/oidc/logout` on the application origin to end its Core session. |
| `GET /api/auth/oidc/app-handoff` | Redeems a native-app handoff code (see below). |
| `POST /api/auth/offers/exchange` | Exchanges a share-link offer for a guest session. |

`returnTo` accepts only a same-origin relative path (`internal/adapter/http/returnto.go`). An OIDC flow failure on the callback redirects to the sign-in screen (`/login?app_signin=failed`), or to the app's callback scheme with an error for a native-app sign-in; a session store failure answers `503`.

### Cookies

| Cookie | Content | Attributes |
|---|---|---|
| Session cookie, name from `OIDC_SESSION_COOKIE_NAME` (default `alkemio_session`) | `<session id>.<base64url HMAC-SHA256 of the id>`, keyed by `SESSION_SIGNING_KEY` | `HttpOnly`, `SameSite=Lax`, `Path=/`, `Secure` and `Domain` from configuration |
| `alkemio_oidc_pre_auth` | HS256-signed state, nonce, PKCE verifier and return path, keyed by `PRE_AUTH_COOKIE_SIGNING_KEY` | `HttpOnly`, `SameSite=Lax`, `Path=/api/auth/oidc`, 30 minutes |
| Kratos session cookie, name from `KRATOS_SESSION_COOKIE_NAME` (default `ory_kratos_session`) | Owned by Kratos; core only forwards it to Kratos when answering a login challenge | Set by Kratos |

The session cookie carries no claims. A value whose signature does not verify is treated as an invalid credential and the cookie is cleared.

### The session record

`internal/session/session.go` defines the record and `internal/adapter/redis/store.go` stores it as JSON under the key prefix `alkemio:sid:`. It holds the Kratos identity id (`sub`), the actor id, the access, ID and refresh tokens, the token expiry, the absolute expiry, the verified email, the authentication methods, creation and authentication times, whether the sign-in reached a second factor, and the client id. This record is the only place the tokens exist outside Hydra.

### Lifetimes

| Bound | Source | Effect |
|---|---|---|
| Idle | `OIDC_SESSION_COOKIE_IDLE_TTL_S` (required) | The Redis key expires after this much inactivity. Admission extends it once more than half of the window has passed, and reissues the cookie. |
| Absolute | `OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S` (required) | Fixed at sign-in. No renewal or refresh moves it. |
| Guest idle and absolute | `core.identity.guest_session` in `alkemio.yml` (defaults 24 hours and 7 days) | The same two bounds for guest sessions. |
| Freshness | `core.identity.session_freshness` (default 15 minutes) | A session younger than this is reported as fresh, which self-service account removal requires. |
| Access and ID token | Client declaration (10 minutes for the browser client) | Rotated through the refresh endpoint. |
| Refresh token | Client declaration (336 hours for the browser client) | Rotated on each refresh. |
| Kratos session | `session.lifespan` in `kratos.yml` | Kratos's own single sign-on session. |

The Redis expiry of a record is the smaller of the idle window and the time left to the absolute bound.

### Refresh

Concurrent refresh calls for one session share a single outcome, and a rotation that completed within `OIDC_REFRESH_LEEWAY_S` (default 30 seconds) is reused instead of repeated. A refusal by Hydra ends the session: the record is replaced by a tombstone and the cookie is cleared with `401`. A Hydra or Redis outage answers `503` and leaves the session in place.

A destroyed session leaves a tombstone for five minutes so that other tabs read an explicit termination rather than appearing never to have signed in. Session updates are compare-and-swap, so a refresh that races a logout cannot restore the session.

### Guest sessions

A guest session is created by the offer exchange endpoint and holds an actor id but no Kratos identity and no tokens. It uses the same cookie and the same admission path. The refresh endpoint answers `204` for it without contacting Hydra. When a guest signs in, the callback upgrades the guest before issuing the user session.

### Native-app handoff

A native app that authenticates in the system browser passes an `app_challenge` (the SHA-256 of a verifier it keeps) to the login endpoint. After the callback, core stores the prepared session under a one-time code for one minute and redirects to the app's registered callback scheme with that code. The app's WebView calls `/api/auth/oidc/app-handoff` with the code and sends the verifier in the `X-Alkemio-App-Verifier` header. A matching verifier establishes the session cookie in the WebView. The code is consumed on first use.

## Bearer tokens

A request without a session cookie may carry `Authorization: Bearer <token>` with a Hydra-issued JWT (`internal/adapter/http/middleware/bearer.go`). Core verifies:

- the signature against Hydra's JWKS (`HYDRA_JWKS_URL`), with the issuer `HYDRA_ISSUER_URL` and the expiry;
- that at least one audience is in `BEARER_AUD_ALLOW_LIST`;
- that the `alkemio_actor_id` claim is present.

The token subject is the Kratos identity id. A failure to fetch the signing keys is reported as unavailable (`503`), not as an invalid token.

## Admission

One chain resolves the actor for every entry point (`internal/adapter/http/middleware/auth.go`). It tries, in order:

1. The session cookie. A valid session yields its actor.
2. A bearer token, when an `Authorization` header is present.
3. No credential at all: the request is admitted as the seeded anonymous actor.

A credential that is present but invalid is never downgraded to anonymous. The one exception is a correctly signed session cookie whose record has expired from Redis: it is treated as no cookie, so the request continues to steps 2 and 3.

After a credential verifies, the actor resolver (`internal/app/actor.go`) admits the actor against the database: the actor must exist and be active, the identity link must not be retired, and the authentication must not predate a cutoff recorded on the link. Parking the account records one cutoff. A support reset of the second factor records another, which applies to every client's original sign-in instant; once it is set, a credential without that instant is refused. A Matrix request refused here answers `M_UNKNOWN_TOKEN`, so the app signs in again. It also evaluates the second-factor rule.

| Outcome | Status | Error code |
|---|---|---|
| Admitted | Request proceeds | |
| Invalid, expired or terminated credential; unknown or inactive actor | `401` | `UNAUTHENTICATED` |
| A second factor is required and the grace period has ended | `403` | `SECOND_FACTOR_REQUIRED` |
| Redis, PostgreSQL or the signing keys unavailable | `503` with `Retry-After: 5` | `SESSION_STORE_UNAVAILABLE` |

### Second-factor rule

The platform and each organization can require a second factor from the people they cover. The deadline is the earliest covering rule's start plus 14 days. After the deadline, admission requires that the sign-in used a second factor and, when the number of second-factor methods was counted at sign-in, that the account holds at least two (`internal/app/second_factor.go`). The rule applies to people who signed in; guests and API keys are outside it.

## Gateway admission and the forwarded identity

The gateway authenticates each request once and forwards the result. Services behind it act on the forwarded identity and do not repeat the check.

### Core's two listeners

| Listener | Address | Serves |
|---|---|---|
| Public | `PORT` (default 8080) | Session and OIDC endpoints, the public GraphQL mount, MCP, Matrix discovery, health. Any path under `/internal/` answers `404`. |
| Private | `CORE_INTERNAL_ADDRESS` (default `:8443`) | The ForwardAuth endpoints, the forwarded GraphQL mount, the Matrix mount, the Kratos login hook and service-to-service calls. Cleartext HTTP/1.1 and HTTP/2. |

### ForwardAuth endpoints

Registered in `cmd/core/identity_forward_auth.go` and `cmd/core/matrix_gateway.go`, all on the private listener and all running the admission chain above.

| Endpoint | Success | Header returned to the gateway |
|---|---|---|
| `GET /internal/forward-auth/app` | `204` | `X-Alkemio-Request-Context` |
| `GET /internal/forward-auth` | `200` | `X-Alkemio-Actor-Id` |
| `GET /internal/forward-auth/matrix` | `204` | `X-Alkemio-Request-Context` and `X-Alkemio-Matrix-Identity` |

`X-Alkemio-Request-Context` is base64url-encoded JSON with the requester and effective actor ids, the anonymous flag, the Kratos identity id, the authentication facts (time, methods, freshness, second factor), the verified email and, for a cookie session, its idle and absolute expiry.

`X-Alkemio-Actor-Id` is the effective actor's UUID. An anonymous request gets the nil UUID.

A failed admission returns its `401`, `403` or `503` to the gateway, which returns it to the client. When admission renewed an idle session, the gateway copies the reissued session cookie onto the response.

### Routes

For each identity-bearing route the gateway first blanks the forwarded header on the incoming request, so the value a service receives is always the one core produced, and then calls ForwardAuth.

| Public path | ForwardAuth | Forwarded to | Credentials removed before forwarding |
|---|---|---|---|
| `/api/private/graphql`, `/graphql` | `/internal/forward-auth/app` | Core private listener, `/internal/app/graphql` | |
| `/_matrix/client/…` | `/internal/forward-auth/matrix` | Core private listener | `Cookie` |
| `/collab/…` | `/internal/forward-auth` | `cmd/collaboration` | |
| File downloads (`GET`/`HEAD` under `/api/files/`), document PDF | `/internal/forward-auth` | `cmd/file` | `Cookie`, `Authorization` |
| `/wopi/token`, `/wopi/files/{id}/lock-status` | `/internal/forward-auth` | `cmd/file` | `Cookie` |
| Matrix media under `/_matrix/client/v1/media/` and media upload | `/internal/forward-auth/matrix` | `cmd/file` | `Cookie`, `Authorization` |
| `/api/auth/…`, `/api/oidc/…`, `/rest/mcp` | none | Core public listener | |
| `/ory/kratos/public/…`, `/hydra/…` | none | Kratos, Hydra | |

Routes with no ForwardAuth are either unauthenticated by nature (sign-in and provider flows) or authenticate inside core (MCP). File uploads and the office suite's WOPI callbacks carry their own signed tokens (an upload token signed by core, a WOPI access token issued by the file service) and are forwarded with the actor header cleared.

### What the services do with it

- Core's forwarded GraphQL mount and Matrix mount decode `X-Alkemio-Request-Context` into the request's actor context (`middleware.ForwardedActor`). A request with no header, more than one, or an inconsistent payload is refused with `401`.
- `cmd/file` reads `X-Alkemio-Actor-Id` and refuses a request without it.
- `cmd/collaboration` runs with `AUTH_MODE=header` and reads the header named by `AUTH_TOKEN_HEADER`. It refuses to start in that mode when the header name is unset or is `Authorization`, because the named header is trusted as given.

### Deployment contract

The forwarded headers are assertions, not credentials: they are not signed, and the private listeners do not authenticate their callers. The services are built to run behind the gateway on a private network. A deployment must therefore ensure that:

- only the gateway and the platform's own services can reach core's private listener, `cmd/file` and `cmd/collaboration`;
- every public route to those services passes through a gateway chain that clears the forwarded header and then calls ForwardAuth, as `deploy/dev/traefik.yml` does;
- Kratos and Hydra reach core's hook endpoints over the same private network.

Client addresses follow the same rule. Core believes `X-Forwarded-For` only when the TCP peer is inside `TRUSTED_PROXY_CIDRS`, and examines at most `TRUSTED_PROXY_MAX_HOPS` entries. With no trusted proxy configured the forwarded address is ignored and the client is the TCP peer.

## Linking an identity to a user

Kratos identities and platform users are different records. The link is a row in `identity_binding` (`db/schema.sql`):

| Column | Meaning |
|---|---|
| `actor_id` | The user actor. |
| `provider`, `external_id` | `kratos` and the Kratos identity id. Primary key. |
| `state` | `bound`, `unconfirmed` or `deleted`. |
| `sessions_not_before`, `platform_sessions_not_before` | Cutoffs: an authentication older than these is not admitted. |
| `credential_types`, `oidc_providers` | The account's credential types, second factors included (`totp`, `webauthn`, `lookup_secret`), and linked social providers, as last observed. `webauthn` means an enrolled key that is not a passkey: the capture reads the keys' metadata, because Kratos keeps a key-less WebAuthn entry on every identity for the schema's e-mail identifier. `User.credentialTypes` serves the types to a viewer with `READ_USER_AUTHENTICATION` on the user. Users who had a second factor before the types carried them were filled in once, for every user, at the first Core start after migration `0055_identity_capture_second_factors` (#395; the user, 2026-12-29). Only a binding's first projection is initial, so that walk records the fact of any change still pending at the start; it reads no capture notice, so it tells nobody of a second factor. |
| `capture_cursor` | The last Kratos capture notice whose second-factor change was told (see Change capture). |

An actor has at most one binding per provider that is not `deleted`.

### Change capture

Core does not rely on Kratos web hooks to learn about registrations. `cmd/kratos-capture install` adds triggers to three Kratos tables (`identities`, `identity_verifiable_addresses`, `identity_credentials`) that write a row to a `kratos_outbox` table in the same transaction as the change and notify a channel. A credential's row also says what changed: the credential type, the Kratos transaction, the row's creation time before and after and, for a WebAuthn credential, its keys' metadata before and after. The rewrite's rule against adding a lock or a trigger covers the Alkemio database only; these triggers are in the Kratos database (the user, 2026-12-29). `cmd/kratos-capture verify` checks that the installed triggers match the expected shape for the pinned Kratos version (`internal/identity/kratos-v26.2.0.json`). The Kratos container runs migrate, install, verify and then serve, in that order.

Core connects to the Kratos database (`KRATOS_CAPTURE_DATABASE_URL`), reads the outbox, and for each changed identity fetches the current identity from the Kratos admin API and projects it (`internal/app/identity_capture_run.go`). A notice is acknowledged only after its projection commits, so a notice is processed again after a failure. The one exception is an active notice for an actor that is parked as kept: restoring is refused, so the refusal is logged and the notice is acknowledged without a restore. The notices carry no secret: no password hash, TOTP secret or recovery code, and of a WebAuthn credential only its keys' metadata (no private key exists on the server). Core waits on the notification channel and also polls at `IDENTITY_CAPTURE_POLL_INTERVAL`. A capture error, a missing or mismatched capture included, is logged and retried at the next poll; core keeps serving (`cmd/core/capture_readiness.go`).

Every change Kratos makes to an identity goes through its identity persister, whatever the path: the self-service settings flow (adding or removing TOTP, WebAuthn keys or recovery codes), the use of a recovery code at sign-in, and the admin API (credential deletion, identity patches such as the support reset of the second factor, identity updates and imports). Each writes the identity's rows in the Kratos database, so the triggers record it, while Core is down too. The admin API runs no self-service hook; the projection does not depend on one. The credential types therefore follow Kratos without a second source. Only an operator bypassing the triggers by hand (`session_replication_role=replica`, `TRUNCATE`) escapes the capture; a disabled trigger fails the capture check.

### Provisioning rules

For an identity with no binding (`internal/app/identity_provisioning.go`):

| Situation | Result |
|---|---|
| No user has the identity's email, and Kratos reports the address verified or the identity signed up through a social provider | A new user, its account and a `bound` binding are created in one transaction. An `identity.registered.v1` event is queued; for a password or passkey sign-up, created by its verification, so is `identity.email_verified.v1`, which the welcome follows. |
| No user has the email, the address is not verified, and the identity has no social credential | Nothing happens until the address is verified, so a mistyped address leaves no user behind. |
| An active user has the email, has no live binding, and Kratos reports the address verified | The existing user is bound to the identity. No new user is created. |
| The same, but the address is not verified | Nothing happens until it is verified. |
| The matching user is not active, or already has a live binding | Refused; the identity gets no actor. |
| The identity is inactive or no longer exists in Kratos | Nothing is created. |

Creation and linking each write an `identity_provisioning` audit entry.

For an identity that already has a binding, core projects the verified email, verification state, accepted terms, password change time, credential types and linked providers onto the user. When Kratos reports the identity deleted, the binding is retired and the user actor is kept.

The security notice for a changed second factor comes from the same capture (the user, 2026-12-29), so it needs no Kratos hook, and each notice comes from the capture notices' own change, not from a later read of the state (the user, 2026-12-29). Kratos replaces a changed credential (it deletes the row and inserts its successor) in one transaction, so a batch's credential notices, grouped by that transaction, hold each change's second factors before and after: TOTP and recovery codes stamped with their credential's creation time, each WebAuthn key that is not a passkey with the time it was added (`internal/adapter/kratoscapture/source.go`). For each transaction that changed them, core writes an `authentication` audit entry with action `second_factor_changed` for each changed method and enqueues `identity.second_factor_changed.v1` in the projection's transaction (`internal/adapter/postgres/identity_capture.go`, `SecondFactorChange` in `internal/app/identity_projection.go`); the fact produces the `second_factor_changed` security notice to that user. Enabling or disabling TOTP, adding or removing a key, and generating or regenerating recovery codes each notify. A factor added and removed again before core catches up tells both, as legacy's settings hook did. Using a recovery code keeps its credential's creation time, and a settings submission that keeps the factors changes nothing, so neither notifies. The bootstrap walk reads no notice and tells nobody. Because the triggers record every Kratos write, a change made while core is down is told when core catches up, and a change through the admin API is told too. Each notice is told once: the binding keeps the last capture notice it told (`capture_cursor`), and a projection writes the binding only over the methods and the cursor it read before it asked Kratos (`IdentityCaptureApplyMethods`). One that another projection overtook, such as a second Core replica reading the same batch, writes nothing, notifies nobody and is retried, and a batch read again after a failed acknowledgement tells nothing more; an older read never writes its set back. Kratos writes an identity's credentials after locking its row, so their notices are numbered in the order they commit. The bootstrap walk reads no notice and leaves the cursor as it is, so a batch told just before it and read again after it tells nothing more. The cursor holds because the outbox keeps its ids: an install creates the table only when it is missing and adds columns in place, so an outbox dropped by hand and created again needs `identity_binding.capture_cursor` cleared, or that binding's notices are skipped until the new ids pass its cursor. The audit entry is the system's, because the capture cannot tell who made the change; a support reset also writes its own entries, attributed to the operator. The support reset removes TOTP, the recovery codes and every WebAuthn key that is not a passkey in one admin `PATCH`, so Kratos stores it in one transaction and the person is told once, by the capture; the reset sends no notice of its own. It removes the WebAuthn credential when it holds a key: Kratos runs WebAuthn with `passwordless: false`, so every WebAuthn key is a second factor, and passkeys are their own method, which the reset leaves alone. A WebAuthn credential without a key, the e-mail identifier entry, is no factor and stays. A reset that removes no second factor tells nobody.

Core also writes to Kratos through its admin API (`internal/adapter/kratos/`): it deletes an identity when Core parks its actor (an identity that was deactivated at the provider is not deleted: the actor is parked and the identity stays inactive and bound), reactivates an identity when its actor is restored and the identity still exists, changes the email, ends the identity's Kratos sessions, and removes second-factor credentials during a support reset (one identity `PATCH`, `RemoveSecondFactors`).

The operator command `core identity reconcile-unconfirmed [--confirm]` re-examines bindings in the `unconfirmed` state against Kratos.

## API keys

API keys admit programmatic clients to the MCP endpoint. They are not accepted anywhere else.

### Storage and lifecycle

Keys live in the `api_key` table (`db/schema.sql`). Core generates 32 random bytes, prefixes the encoding with `mcp_`, and stores only the SHA-256 of the resulting string. The plaintext is returned once, in the result of the mint mutation.

| Field | Notes |
|---|---|
| `actor_id` | The actor the key acts as. |
| `name`, `description` | Name is required, 1 to 128 characters. |
| `scopes` | One or both of `read` and `tools`. |
| `expires_at` | Optional; must be in the future when given. |
| `revoked_at`, `revoked_by` | Set on revocation. |
| `last_used_at`, `last_used_from_ip` | Updated on each admitted use. |

A key is live while it is not revoked and not expired. Each actor type has a cap on live keys in `entity_type_config.api_key_live_cap`: 10 for a user, 1 for a service actor, and 0 (minting refused) for every other type.

The GraphQL surface (`internal/adapter/graphql/schema/actors.graphql`, `viewer.graphql`):

| Operation | Rule |
|---|---|
| `viewer.apiKeys` | The caller's own keys, metadata only. |
| `User.apiKeys` | Another user's keys, subject to the field read rule on that user. |
| `mintApiKey` | For the caller's own actor, any authenticated actor. For another actor, the caller needs the `ACTOR_API_KEY_MINT` privilege on it. |
| `revokeApiKey` | The key's own actor, or a caller with `PLATFORM_USERS_ADMIN` on that actor. Revoking twice returns the already revoked key. |

Minting and the first revocation write an `mcp_api_key` audit entry in the same transaction as the change.

### Admission at the MCP endpoint

`/rest/mcp` (`internal/adapter/http/mcp_whiteboard.go`) accepts a key in either of two places: the `X-MCP-API-Key` header, or `Authorization: Bearer` when the token starts with `mcp_`. Core hashes the value, looks up a live key, and resolves the key's actor through the same actor admission as any other credential. The request then runs as that actor with the authentication method `mcp_api_key`.

A request without a key goes through the ordinary admission chain, so a session cookie or a Hydra bearer token also works. Anonymous requests receive `401`.

Scopes only narrow: `read` is required to read MCP resources and `tools` to call tools; without `tools` the tool list is empty. A scope never grants anything the actor could not already do; every operation still passes the actor's own authorization checks. Requests admitted by cookie or Hydra bearer are not scope-limited.

A caller may send `X-Alkemio-On-Behalf-Of` with an actor id to act for another actor. Core admits this only for an actor the caller is allowed to act for.

When the request carries an `Origin` header, it must be one of `CORS_ALLOWED_ORIGINS`.

## Configuration

Every setting is read in `internal/config/`. A setting can come from an environment variable or from the service's section of the YAML file named by `ALKEMIO_CONFIG_PATH` (the repository's `alkemio.yml` is the reference). The YAML key is the lower-case form of the variable name, and the environment variable wins when both are present. An unknown key in a service section is ignored with one logged warning that names the file, the service and the keys; it does not stop the start. Secrets are expected from the environment.

Core refuses to start unless `IDENTITY_ENABLED` is `true`.

### Endpoints and clients

| Variable | Default | Meaning |
|---|---|---|
| `PUBLIC_BASE_URL` | `http://localhost:3000` | Browser-facing origin of the platform. Fills the `public_origin` placeholder in client declarations. |
| `HYDRA_ISSUER_URL` | `http://localhost:3000/` | Issuer, matched exactly, trailing slash included. Served to clients as `config.authentication.issuer`. |
| `HYDRA_JWKS_URL` | `http://localhost:3000/.well-known/jwks.json` | Signing keys for bearer verification. |
| `HYDRA_ADMIN_URL` | `http://localhost:3000/hydra/admin` | Hydra admin API. |
| `HYDRA_PUBLIC_INTERNAL_URL` | `http://localhost:4444` | Hydra's public API on the private network, used to forward token revocation. Must be plain HTTP and a different host and port from the issuer. |
| `ALKEMIO_WEB_CLIENT_ID` | `alkemio-web-go` | The browser session client. Must be a declared client that receives the actor claim. |
| `OIDC_WEB_REDIRECT_URI` | `http://localhost:3000/api/auth/oidc/callback` | Callback URL of the session flow. |
| `BEARER_AUD_ALLOW_LIST` | `alkemio-web, synapse-client, element-client, ecosystem-analytics` | Audiences accepted on bearer tokens. |
| `OIDC_HTTP_TIMEOUT` | none, required | Timeout for calls to Hydra. |
| `OIDC_REFRESH_LEEWAY_S` | `30` | Window in which a completed refresh is reused. |
| `AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER` | `http://localhost:4434` | Kratos admin API, as core reaches it. |
| `AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER` | `http://localhost:3000/ory/kratos/public` | Kratos public API, as core reaches it. |
| `KRATOS_PUBLIC_BASE_URL` | `http://localhost:3000/ory/kratos/public` | Kratos public API, as the browser reaches it. |
| `KRATOS_SESSION_COOKIE_NAME` | `ory_kratos_session` | Name of Kratos's session cookie. |
| `KRATOS_OIDC_ENABLED_PROVIDERS` | none, must be set | Enabled social sign-in providers, comma-separated. May be empty. |
| `ELEMENT_WEB_PUBLIC_URL` | unset | Origin of a self-hosted Element Web. Setting it enables the `element-web` client. |
| `CORS_ALLOWED_ORIGINS` | `http://localhost:3000, http://localhost:3001` | Origins allowed on the browser-facing and MCP endpoints. |

### Session

| Variable | Default | Meaning |
|---|---|---|
| `SESSION_SIGNING_KEY` | none, required | Key for the session cookie signature. Hex or base64, at least 32 bytes decoded. |
| `PRE_AUTH_COOKIE_SIGNING_KEY` | none, required | Key for the pre-auth cookie. Same format rule. |
| `OIDC_SESSION_COOKIE_NAME` | `alkemio_session` | Session cookie name. The gateway needs the same value to pass renewed cookies through. |
| `OIDC_SESSION_COOKIE_DOMAIN` | unset | Cookie domain. Unset gives a host-only cookie. |
| `OIDC_SESSION_COOKIE_SECURE` | `false` | Sets the `Secure` attribute. Must be `true` when `ENVIRONMENT` is `production`, or core refuses to start. |
| `OIDC_SESSION_COOKIE_IDLE_TTL_S` | none, required | Idle bound in seconds. |
| `OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S` | none, required | Absolute bound in seconds. |
| `REDIS_HOST`, `REDIS_PORT` | `localhost`, `6379` | Session store. |

In `alkemio.yml`, under `core.identity`:

| Key | Default | Meaning |
|---|---|---|
| `session_freshness` | `15m` | Age below which a session counts as fresh. |
| `guest_session.idle` | `24h` | Guest idle bound. |
| `guest_session.absolute` | `168h` | Guest absolute bound. |

These durations must be positive whole seconds.

### Gateway, listeners and capture

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | Public listener. |
| `CORE_INTERNAL_ADDRESS` | `:8443` | Private listener. |
| `TRUSTED_PROXY_CIDRS` | unset | Networks of the proxies whose forwarded client address core believes. |
| `TRUSTED_PROXY_MAX_HOPS` | none | Required with `TRUSTED_PROXY_CIDRS`; rejected without it. |
| `KRATOS_CAPTURE_DATABASE_URL` | none | Kratos database, read by core's identity capture. Required when the poll interval is set. |
| `IDENTITY_CAPTURE_POLL_INTERVAL` | unset | Poll interval of identity capture. `alkemio.yml` sets `1s`. |
| `KRATOS_DATABASE_URL` | none, required | Kratos database, used by `cmd/kratos-capture`. |

`cmd/collaboration` reads `AUTH_MODE`, `AUTH_TOKEN_HEADER` and `AUTH_SERVICE_URL` (core's private listener) in `cmd/collaboration/internal/config/`.

### Development files

| File | Content |
|---|---|
| `deploy/dev/dev.env` | Development values for all of the above, including fixed development-only keys. Not for any shared or production deployment. |
| `deploy/dev/compose.yml` | Kratos, Hydra, Redis, PostgreSQL, the gateway and the services, with Hydra's challenge and hook URLs pointed at core. |
| `deploy/dev/traefik.yml` | The gateway routes and ForwardAuth chains. |
| `deploy/dev/kratos/` | Kratos configuration, identity schema, login hooks and provider profiles. |
| `deploy/dev/oidc.env` | The enabled social sign-in providers for the Kratos container. |
