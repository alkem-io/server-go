# Events, notifications and search

Everything the server does after a request has committed runs from one mechanism: a transactional outbox in PostgreSQL, relayed to a NATS JetStream stream and handled by durable consumers. Activity feeds, the notification inbox, email and push delivery, contribution reporting and the Elasticsearch search index are all projections built by those consumers. None of them is written inline by a mutation. A failed message is retried, and the search index can be rebuilt from PostgreSQL (see [Search](#search)); the activity log cannot be rebuilt from the facts, which are kept for seven days.

This page describes that pipeline as it is implemented in `cmd/core`, `internal/adapter/nats`, `internal/app`, `internal/kind`, `internal/search`, `internal/adapter/search`, `internal/reporting` and `db/schema.sql`.

## Overview

```
mutation tx ──► outbox row ──► relay ──► JetStream stream ALKEMIO ──► durable consumer per capability
 (PostgreSQL)   (same tx)     (1 s poll)  alkemio.<kind>.<aggregate>      ├─ activity       → activity table
                                                                          ├─ notifications  → notification + notification_delivery
                                                                          ├─ search         → Elasticsearch entity index
                                                                          ├─ search-reindex → full index pass
                                                                          ├─ reporting      → Elasticsearch contribution index
                                                                          ├─ identity       → identity provider lifecycle
                                                                          ├─ matrix-device-revocation → Matrix device grants
                                                                          ├─ invitation_claim → membership invitations
                                                                          ├─ geocoding      → coordinates of a changed location
                                                                          └─ vc-mentions, vc-replies → virtual contributor invocations
```

## The transactional outbox

### Writing a fact

A mutation enqueues its events through `Transaction.Enqueue` (`internal/adapter/postgres/transaction.go`) inside the same database transaction as its domain writes. Either both commit or neither does, so a fact never describes a change that was rolled back and a committed change never lacks its fact.

`Enqueue` does three things before inserting:

1. It refuses any kind that is not declared in the registry.
2. It calls the SQL function `outbox_event_facts`, which overwrites declared payload fields with values observed in the database in that transaction (subject, parent, containing space, root space, post kind, attribution, actor and subject references). Caller-supplied values for those fields are discarded. A required observation that is missing aborts the transaction.
3. For kinds bound to reporting, it freezes an event-time snapshot of the subject's ancestor chain and actor types into the payload.

The row also records the request's correlation id and the W3C trace parent of the producing span, when there are any.

### The `outbox` table

| Column | Meaning |
|---|---|
| `id` | `bigint` identity. The business identity of the event for its whole life. |
| `kind` | Wire kind, for example `post.published.v1`. |
| `aggregate_id` | The entity the event is about; the platform id for global events. |
| `correlation_id` | Request correlation id; null for background work. |
| `trace_parent` | W3C `traceparent` of the producing span; null for background work. |
| `payload` | JSON object. |
| `created_at` | Event time. |
| `redelivery` | Transport retry generation, starting at 0. Only an operator replay increments it. |
| `published_at` | Set when the broker has accepted the message. Null means pending. |
| `notification_intake_complete` | Set by the notification consumer when it has projected the row. |

A partial index on `id WHERE published_at IS NULL` serves the relay. A trigger on the table keeps actor display facts in the payload in the frozen, redactable form shared with activity and notification payloads.

### Kinds

A kind is a dot-separated lower-case name ending in `.v<n>` (`ValidOutboxKind` in `internal/app/outbox.go`). The suffix versions the payload. Each kind is one `attribute_type` row with `kind = 'outbox'`; its `value_schema` is the JSON Schema of the payload and its `options` declare:

| Option | Effect |
|---|---|
| `class` | `fact`, `command` or `reconcile`. |
| `bindings.<capability>` | A consumer for this kind: `owner`, `handler`, `class`, `replay`, `deliver_new`, optional `missing_source`. |
| `retention.published_max_age_seconds` | Required: the kind's lifetime. A published row lives this long from publication, and its broker message expires this long after the row's creation; an unpublished row older than this is abandoned instead of published. So no message outlives its row. A kind without it fails startup. `null` declares a kind that never expires, only the security commands (identity deletion, deactivation and reactivation): an unpublished row keeps retrying, the broker message has no TTL and waits for its consumer, and the row stays for the consumer's source check. Their acked messages and rows stay too, one per account lifecycle action. |
| `replay.enabled` | Whether an operator may replay the kind. |
| `producer.fact_fields` | The payload fields `outbox_event_facts` stamps. |

The registry is loaded once at startup. There is no second list of kinds in Go: a kind the registry does not declare cannot be enqueued, and a binding names its handler by string.

The seed declares 53 kinds, in these families:

| Family | Kinds |
|---|---|
| Activity | `activity.calendar.event.created.v1`, `activity.callout.link.added.v1`, `activity.discussion.comment.v1`, `activity.memo.created.v1`, `activity.post.comment.v1`, `activity.subspace.created.v1`, `activity.update.sent.v1`, `activity.whiteboard.created.v1`, `activity.whiteboard.content.modified.v1`, `activity.whiteboard.framing.content.modified.v1` |
| Content | `post.published.v1`, `post.response.created.v1`, `post.changed.v1`, `post.poll_voted.v1`, `post.poll_edited.v1`, `post.reaction_added.v1`, `post.gallery_image_added.v1`, `forum.discussion.created.v1`, `about.location.changed.v1` |
| Membership | `member.joined.v1`, `membership.requested.v1`, `membership.decided.v1` |
| Messaging | `chat.message.changed.v1`, `chat.message.text.changed.v1`, `contact.message.v1` |
| Identity | `identity.registered.v1`, `identity.email_verified.v1`, `identity.email_changed.v1`, `identity.password_changed.v1`, `identity.second_factor_changed.v1`, `identity.user_profile_removed.v1`, `identity.deactivate.v1`, `identity.reactivate.v1`, `identity.delete.v1`, `identity.matrix_device.revoke.v1` |
| Platform | `space.created.v1`, `space.content_edited.v1`, `platform.role.changed.v1`, `platform.settings.changed.v1`, `template.defaults_cleared.v1` |
| Documents | `access.changed.v1`, `document.opened.v1`, `document.viewed.v1`, `document.edited.v1`, `document.deleted.v1`, `document.office_created.v1`, `document.office_replaced.v1`, `collab.seed.v1`, `collab.reset.v1`, `file.copy.v1` |
| Virtual contributors | `ai.result.v1` |
| Search | `entity.changed.v1`, `search.reindex.v1` |

## The relay

Each core process runs one relay loop (`runOutboxRelay` in `cmd/core/outbox.go`). Every second it:

1. reads up to 100 rows with `published_at IS NULL`, in `id` order;
2. publishes each to JetStream;
3. after the broker acknowledges, sets `published_at` on the row matching both `id` and the `redelivery` it read.

A batch stops at the first publish or write-back error and resumes on the next tick. Because the write-back follows the publish, a crash between the two republishes the row: delivery is at least once. Several core replicas may relay the same row; they send the same message id, which the broker deduplicates within its window.

A row older than its kind's lifetime is not published; a kind that never expires keeps retrying. It is deleted and an `audit_entry` with category `outbox`, action `abandoned` is written in the same transaction, recording the outbox id, kind, subject ids and age.

## Stream, subjects and envelope

| Property | Value |
|---|---|
| Stream | `ALKEMIO`, created or updated on connect |
| Subjects | `alkemio.>` |
| Storage | File |
| Retention | Limits policy |
| Duplicate window | 2 minutes |
| Per-message TTL | Enabled; ends the kind's lifetime after the row's creation; none for a kind that never expires |
| Subject of a message | `alkemio.<kind>.<aggregate_id>` |

The message body is a JSON envelope:

```json
{"v":1,"kind":"post.published.v1","aggregate_id":"<uuid>","outbox_id":"123","created_at":"<RFC 3339 UTC>","payload":{}}
```

`outbox_id` is the row id as a decimal string. `created_at` is the row's event time, not the publish time.

| Header | Value |
|---|---|
| `Nats-Msg-Id` | `<outbox id>:<redelivery>` — the broker deduplication key |
| `Alkemio-Outbox-Id` | The outbox id |
| `Alkemio-Outbox-Redelivery` | The redelivery generation |
| `X-Correlation-ID` | The row's correlation id, when present; consumers restore it into their logging context |
| `traceparent` | The row's trace parent, when present; consumers continue the trace from it |

The connection retries indefinitely with a one-second wait. At startup, connecting and registering consumers retry transient broker failures with exponential backoff capped at 30 seconds.

### Live signals

`internal/adapter/nats/live.go` also publishes loss-tolerant signals on plain NATS subjects `live.<topic>.<key>`, outside the stream: only current subscribers receive them and nothing is stored. They are sent after commit to tell connected clients that something appeared (`created`, keyed by each ancestor of the new item) or that an inbox changed (`inbox`, keyed by recipient). GraphQL subscriptions follow these, and can also follow a fact's subject directly.

## Consumers

### One durable consumer per capability

At startup `serveWithOutbox` groups the registry's bindings by capability and creates one JetStream durable pull consumer for each, named after the capability and filtered to `alkemio.<kind>.*` for every kind bound to it. A capability has exactly one handler (two capabilities may share one); core refuses to start if a capability declares two.

| Capability | Handler | Result |
|---|---|---|
| `activity` | `activity.materialize` | Rows in `activity` |
| `notifications` | `notifications.intake` | Rows in `notification` and `notification_delivery` |
| `search` | `search` | Entries in the Elasticsearch entity index |
| `search-reindex` | `search-reindex` | A full pass over the index |
| `reporting` | `reporting` | Documents in the contribution index |
| `identity` | `identity.lifecycle` | Deactivate, reactivate and delete at the identity provider |
| `matrix-device-revocation` | `matrix-device-revocation` | A Matrix device grant revoked after its token was revoked at the provider (see [Identity and sessions](identity-and-sessions.md#token-revocation)) |
| `invitation_claim` | `membership.invitation_claim` | Pending invitations claimed by a newly registered or verified user |
| `geocoding` | `geocoding` | Coordinates stored for an entity whose location changed (`about.location.changed.v1`) |
| `vc-mentions` | `ai.invocation` | A virtual contributor invocation started from `chat.message.changed.v1` |
| `vc-replies` | `ai.invocation` | The same handler, for the `ai.result.v1` fact that reports an invocation's outcome |

`reporting` is disabled when no reporting index is configured, `search` and `search-reindex` when no Elasticsearch URL is configured, and `notifications` when `NOTIFICATIONS_DISABLED=true`. A disabled capability gets no consumer and is left out of retention accounting. Core also runs a separate durable consumer, `vc-engine-completion`, on the subject `alkemio.ai.engine.completion` for the completions the AI engine publishes; those are not outbox facts.

Consumer settings: explicit acknowledgement, unlimited broker redelivery, and the backoff list from `capability_consumer_backoff` (required; `alkemio.yml` sets `[1s, 5s, 30s, 2m, 10m]`). A consumer takes one message at a time (`MaxAckPending = 1`), except `search`, which coalesces: it takes up to 100 at once and waits 30.25 seconds for an acknowledgement (its 250 ms window plus 30 seconds). `search-reindex` waits 30 minutes for one (`cmd/core/outbox.go`), so a full pass can finish before the broker redelivers. A binding with `deliver_new` starts at messages published after the consumer was created; the others start from the beginning of the stream.

When Collaboration uses the PostgreSQL metadata store, each instance has an ephemeral consumer for `document.deleted.v1`, and, in the `authzeval` authorization mode, one for `access.changed.v1`.
The first closes the deleted document’s room. The second rechecks live sessions for the affected actor or subtree through private Core requests of at most 100 pairs each and ends sessions that lose their held mode. If an ephemeral consumer is recreated, it resumes from its previous position.
When `WOPI_COLLABORA_URL` is set (which requires `NATS_URL`), File replicas share the durable `wopi-access-change` consumer, created to receive only the facts published after it, and acknowledge after committing token deletions. Each File start also rechecks every stored token once, which covers the tokens issued before the consumer existed.

A fact whose handling fails is delivered again for as long as it fails, a second after the first failure and ever more slowly (1, 2, 4, 8 and 16 seconds, then 30 seconds between deliveries). A fact whose payload is malformed is terminated instead. Both recheck clients (`FileCoreClient.LiveAccess`) ask a snapshot's pairs in document order, one batch after another. A batch Core answers with a failure leaves its pairs unchanged and the next batch is still asked. A batch Core does not answer at all, with no connection or after the client timeout, ends the asking: the remaining pairs stay unchanged and the fact is delivered again. How Core answers each batch is described in [Authorization](authorization.md#live-access-rechecks).

The fact names the smallest scope that covers what changed: a credential an actor holds names the actor (`scope: actor`), a change under an entity names its subtree, and a change that reaches others through a credential an organization or space lends, or one whose reach is not known, names the platform and rechecks every live session. Parking a user, a virtual contributor or an account names the parked actor and its subtree; parking an organization names the platform. An invitation held by an organization or a virtual contributor lets its account's admins read the invited space while it is open, so every change of such an invitation's state, a parking that cancels it included, names the invited space's subtree.

### Delivery guarantees

Delivery is at least once and unordered across rows. Handlers are written so that repeating a message is harmless: they key their effect on the outbox id or re-read current state.

For each message the consumer (`internal/adapter/nats/consumer.go`):

1. Decodes the envelope and the redelivery header. An undecodable message never reaches a handler.
2. Reads the current `redelivery` of the source row from the database.
   - If the row's generation is newer than the message's, the message is superseded and acknowledged.
   - If it is older, the message is invalid.
   - If the row is gone, the message is invalid, unless the binding's policy is `destination_receipt` and the handler confirms the effect was already applied, in which case it is acknowledged.
   - If the database read fails, the message is negatively acknowledged with the backoff delay.
   - The activity handler reads its source row itself, so this check runs for it only from the sixth delivery on. It acknowledges a missing source at once, logging a `source_missing` warning, since the event has no remaining payload to materialize.
3. Calls the handler. Success is double-acknowledged.
4. On failure, or for a message marked invalid above, negatively acknowledges with the delay for that delivery number. A message gets five delivery attempts; on the fifth, or any later delivery, it is quarantined.

**Quarantine** writes a dead letter and then acknowledges. A dead letter is an `audit_entry` row with category `outbox` and action `dead_letter`, holding the capability, the NATS subject, the outbox id, the redelivery and a reason, with the fact's aggregate as the entry's subject; the payload is not copied. A message that could not be decoded has no outbox id: its entry holds the stream and sequence instead. The id is a deterministic UUID derived from the capability, outbox id and redelivery (or stream and sequence), so repeated quarantine of the same attempt writes one row. If the dead letter cannot be stored, the message is negatively acknowledged and tried again later, so a message is never dropped without a record.

### Coalescing consumers

The `search` consumer runs in coalescing mode. After the first message it keeps pulling for a 250 ms window, up to 100 messages, then makes one reconcile call for the distinct targets of the whole window. Each message keeps its own admission check and is acknowledged only if all of its own targets succeeded. This turns a burst of edits to one entity into one index write.

### Operator replay

`ops(command: "outbox-replay", args: {ids: ["<outbox id>"], capability: "<capability>"})` republishes dead-lettered rows. It requires the `PLATFORM_OPERATIONS_ADMIN` privilege on the platform. In one transaction it checks that the kind and capability are declared replayable, that the row is still within its publication deadline, that the row is published, and that a dead letter exists for the current attempt; it then increments `redelivery`, clears `published_at` and appends a `platform_operations` audit entry. The relay publishes the row again under a new message id. Every capability bound to the kind receives the replay, which is why a kind is replayable only when all its bindings declare `replay`.

### Retention of published rows

A periodic sweep (`SweepExpiredPublishedOutbox`, every `SWEEPER_INTERVAL_S` seconds, 60 by default) deletes published rows older than the kind's lifetime since publication, at most 1,000 rows in all per run, found in one read of the published-row index and taken in no particular order: every due row goes in some sweep. The seed gives every kind seven days, except the security commands, which never expire. The normal expiry of a published event writes no audit entry; only a row whose notification intake never completed is an abandonment, and the sweep writes its `outbox`/`abandoned` audit entry in the same transaction. The same sweep deletes finished AI invocations once the longest lifetime has passed since they finished: their result's message has expired by then.

## Activity

The `activity` table is an append-only event log in one table, read through its scope, actor, subject and time-ordered indexes. Feeds are computed at read time from it; there are no per-user feed tables. Activity is kept indefinitely: no retention policy applies and no job deletes rows by age. A row is removed only when its subject, scope or root entity is deleted, and the display facts of an erased actor are dropped from its payload, so the feed shows a placeholder.

The `activity.materialize` handler re-reads the source outbox row, verifies that the message matches it, redacts erased actor facts from the payload, and inserts one row whose `id`, `type`, `actor_id` and `subject_id` come from the SQL function `activity_projection`. For content under a callout, `scope_id` (the containing space) and `root_id` (the top-level space) are resolved from the subject's ancestry at insert time; for everything else they come from the function. The insert is skipped when the row already exists or when a referenced entity is gone. The handler reports the outcome as `applied`, `duplicate`, `invalid`, `not_selected` or `activation_age_exceeded`; the last occurs only for a kind whose binding declares a maximum age, and no shipped kind does (every activity kind is `all-retained`). When a row was inserted, a `created` live signal goes to the scope space and every space above it after commit.

Kinds bound to `activity` include the `activity.*` family, `post.published.v1`, `post.response.created.v1` and `member.joined.v1`. Creating a text response or task under a published post in a space records `post-created` activity.

The two whiteboard content kinds are enqueued by the collaboration service's save, not by a GraphQL mutation. A live editing connection is noted the first time it changes a whiteboard; the next save records the document's new version and, in the same transaction, one fact per noted connection, attributed to that connection's editor (`SaveCollaborationDocument` in `internal/adapter/postgres/collaboration.go`). `activity.whiteboard.framing.content.modified.v1` is for a whiteboard that is a callout's content, `activity.whiteboard.content.modified.v1` for one that is a response. A save attempt carries its editors once, so a failed save records no activity for them.

The GraphQL queries `activity` and `spaceActivity` (`internal/adapter/graphql/schema/notifications.graphql`) page over the table with a cursor of `(created_at, row id)`. The read runs inside the caller's read scope and the database marks each candidate row visible or not for that caller; only visible rows are returned, and a page made entirely of hidden rows still advances the cursor. When `totalCount` is selected, the same statement counts the rows the caller may see that match the filters, independent of the cursor.

Without a total, the read looks back from the cursor in time windows of whole UTC months (the cursor's month, then 1, 2, 4 and more months) until the page is full; where a window boundary falls never changes the answer. For a feed over more than one space, the first two one-month windows read an index led by the UTC month (`idx_activity_month`), where one month's rows of every space lie together, so a window costs about one index probe instead of one per space. The page's own rows are read from that index too, but only when they fall in one month and come from more than one space. Wider windows, single-space feeds and single-space pages read the per-space index (`ReadActivityPage` in `internal/adapter/postgres/queries/activity_read.sql`).

## Notifications

### Purposes

A notification purpose is an `attribute_type` row with `kind = 'notification'`. Each declares:

| Option | Meaning |
|---|---|
| `category` | `messages`, `organization`, `platform`, `space_admin`, `space_member` or `virtual_contributor` |
| `channels` | Subset of `inapp`, `email`, `push` |
| `defaults` | Whether each channel is on when the user has not chosen |
| `locked` | Channels the user cannot change |
| `source_kinds` | The outbox kinds that can produce it; absent on the four purposes sent through a fixed e-mail route (an e-mail address change, and an organization or space invitation to a user not yet on the platform) |
| `debounce` | Per channel: `mode` (`immediate`, `leading` or `digest`) with `quiet` and `max` in seconds |
| `channels_by_actor_kind` | Channel restrictions by recipient type; guests receive none |
| `support_fallback` | Whether an email may go to the platform support address when there is no other destination |
| `source_privilege` | The privilege a recipient must hold on the fact's aggregate and the source of an inbox notice. The default is `READ`. |

`db/notification-catalog.tsv` is a reference listing of the user-facing purposes with their category, channels and defaults; no code or test reads it, and the rows in `db/seed/attributes/attribute_type.tsv` are the source. Clients read the live registry through the `notificationKinds` field of the `config` query.

For example, `post.published.v1` produces `post_published`, `member.joined.v1` produces `member_joined` and three others, and `chat.message.changed.v1` produces `mention`, `comment_reply`, the conversation-message purposes and several more, and `chat.message.text.changed.v1` (an edit, or the removal of one) produces `mention` and, for an edit only, `user_conversation_event`.

Most purposes are `immediate` on every channel. The two conversation-message purposes are e-mail only and `digest`, and the reaction purpose is `leading` on email. In the seed a direct conversation digests e-mail after 300 seconds of quiet (1,800 at most) and a group conversation after 1,200 (3,600 at most). The reaction e-mail is `leading` with 300 seconds of quiet. Conversation digests default to off. A chat's push is no digest: each event a member's push rules notify them of is one immediate push under `user_conversation_event` ([Messaging and Matrix](messaging-and-matrix.md#mentions); the user's decision of 2027-01-02, verbatim: '"My recommendation: follow everyone else" yes'). A digest is a chat's e-mail, so a push digest window opened before the upgrade ends with no delivery, whatever an earlier preference chose; the upgrade also ends, unsent, as `superseded`, a group chat's mention push and a chat digest's push still queued or waiting to be retried.

Five purposes declare `source_privilege: READ_META`. Four are membership notices (`invitation_received`, `organization_invited_to_space`, `vc_invited` and `user_membership_space_community_joined`, which also carries the declined-application notice). They reach invitees, admins of an invited organization, admins of the account that hosts an invited virtual contributor, and declined applicants who can see the space card. For a top-level space, the invitee role grants `READ` only when the space inherits rights. A declined application grants no role.

The fifth purpose, `platform_admin_space_created`, reaches platform Support and License Managers who can see the new space's metadata, including when the space is private.

Organization applications, associate joins and invitation outcomes addressed to organization admins require `GRANT` on the organization. A stored one is deleted when a role change (demotion, leaving, removal) leaves its recipient without `GRANT` on the organization, and when the recipient or the organization is parked; getting the role back restores nothing. Organization applications and organization invitations to a space fall back to the e-mail address in `core.notifications.organization_invitations.support_email` (or `NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL`) when the organization has no active admin; Core refuses to start if that address is empty while such a purpose is active. The in-app payload of an organization invitation decision carries `withheld_roles`, the names of the offered roles that were not given, and omits it when every offered role was given; space, user and virtual contributor decisions name the role in e-mail only.

A mention of an organization (`organization_mention`) and a message to it (`organization_message`) reach its admins and owners, once per person. The other organization notices go to its admins only.

When an administrator approves a space application or adds a member directly, the member-joined notice goes to the other space admins on their enabled channels. The new member still gets their own welcome according to their notification preferences.

The notice for a platform role change, `platform_admin_user_global_role_changed`, has its audience and defaults under [Platform roles and administration](actors-and-membership.md#platform-roles-and-administration). When a user's profile is removed, `platform_admin_user_profile_removed` (from `identity.user_profile_removed.v1`) reaches the users who hold `users-admin` on the platform, except the operator who removed it (`internal/kind/notification_outcomes.go`).

The notices for chat messages, mentions and replies follow the rules in [Messaging and Matrix](messaging-and-matrix.md#mentions): a muted conversation silences its pushes, digests and group-chat mentions for that member (comment and update rooms are not affected by mute), and a message of kind `m.notice` raises nothing in a comment or update room, while in a direct or group chat the reader's push rules decide it, their default `.m.rule.suppress_notices` stopping it.

### Intake

The `notifications.intake` handler (`MaterializeNotification` in `internal/adapter/postgres/notification_repo.go`) turns one fact into inbox rows and delivery rows in one transaction:

1. **Claim.** It sets `notification_intake_complete` on the outbox row. If the flag was already set, the message is a duplicate and nothing happens. If the fact is older than the platform's activation window (24 hours in the seed), intake is skipped.
2. **Resolve.** For each purpose whose `source_kinds` contains the fact's kind, the purpose's Go handler (`internal/kind/notification*.go`, registered with `RegisterNotification`) reads current state and returns an audience and a renderer. The registry names each kind's purposes when core starts, and intake reads their options by key for each fact: a changed option applies to the next fact, a new purpose or `source_kinds` entry from the next start. An audience is a set of named recipients, the holders of given roles on a resource, or a declared audience, minus exclusions such as the acting user. A declared audience reaches the actors of the entity types whose `authz_audiences` name it, also read at startup.
3. **Decide.** Go flattens every purpose's audience into key rows: a named recipient, a role on a resource, or an entity type of a declared audience, each carrying its purpose's exclusions. One SQL statement (`NotificationRecipientDecisions`) reads them as one set and expands them into recipients. It keeps only actors that are not parked and that hold the purpose's `source_privilege` (`READ` by default) on the fact's aggregate. One `authz_holders` evaluation answers this for every recipient, each as that recipient, and the answer is kept per purpose, so one recipient can be kept for one purpose of a fact and withheld from another. It joins each recipient's stored preferences and remaining push allowance. Intake reads each of its inputs as one keyed set, the recipients, their faces and their link paths included, so a fact with twelve recipients runs the statements one with two does.
4. **Select channels.** A channel is used when the purpose offers it, the recipient's preference (or the default) enables it, the recipient's actor kind allows it, and — for email — the recipient has an address.
5. **Schedule.** `immediate` channels proceed. A `leading` channel sends the first notice and drops the rest until `quiet` seconds have passed. A `digest` channel never sends at intake: it records a pending window per recipient, and the delivery worker renders the digest once `quiet` seconds pass without a new notice, or `max` seconds after the first.
6. **Render and store.** The renderer produces the per-channel payload. In-app rows go to `notification`; email and push rows go to `notification_delivery`. An `inbox` live signal is sent to each recipient after commit.

If the source or its sender has been removed or erased by the time intake runs, the fact is suppressed and logged rather than failed. A fact that removes a chat message deletes the in-app rows produced for that message and suppresses its queued e-mail and push rows with `source_removed`.

### Recipient preview

The `notificationRecipients` query (its `eventData` input names `sourceKind`, `purpose`, `entityId`, `triggeredBy` and `context`, and it pages with `first` and `after`) answers who would be notified by a fact without enqueuing it (`internal/app/notification_preview.go`, `internal/adapter/postgres/notification_preview.go`). It requires `PLATFORM_SETTINGS_ADMIN` on the platform and `READ` on `entityId`. `sourceKind` is an outbox kind, `entityId` its aggregate and `context` its payload, which must satisfy the kind's schema. The query runs the resolve, decide and channel-selection steps of intake against current state, writes nothing, and returns the recipients per channel (`emailRecipients`, `inAppRecipients`, `pushRecipients`) as id and display name, optionally narrowed to one `purpose`. Pages are ordered by recipient id and continue from a sealed cursor bound to the same arguments.

### In-app inbox

`notification` holds one row per recipient per fact per purpose, partitioned by month on `created_at`.

- The id is deterministic: a UUIDv5 of the recipient and `<outbox id>:<purpose>`. `created_at` is the event time. Redelivering or replaying a fact therefore writes the same rows.
- `payload` is frozen at intake: typed references (`refs` to the actors, spaces, posts, rooms, messages, organizations and requests involved) and a few small fields (`emoji`, `role_changes`, `outcome`, `chat_name`, `withheld_roles`). The one exception is the profile-removed notice, which holds its text. Names and titles are read when the notice is displayed. `messageText` is the current text of the comment or update the notice points to (the newest edit; a redacted message has none) and `messageMediaKind` is `IMAGE` or `FILE` for an attachment; each is read only when selected.
- `state` is `unread`, `read` or `archived`; marks are the recipient's own data.

A notice is listed only while its reader still holds the purpose's source privilege on each referenced space and room. A purpose that declares its source privilege uses organization references when the payload has no space reference. A contact-message notice also requires `READ` on the message's scope. Losing the privilege hides the notice without deleting it.

Clients use `notifications` (paged, `first` from 1 to 100 and 20 by default; filterable by category, by state and by the source's own space as the payload's space reference names it; archived rows hidden unless the state filter names them), `viewer.unread` (unread counts in total, by category and by space; a notice counts under every space its payload names, and one naming no space counts in the total and by category only), `markNotifications`, and the `notificationsUnreadCount` subscription. `markNotifications` with `ids` sets any state, and `UNREAD` clears `readAt`; without `ids` it accepts only `READ` and marks every unread notice, optionally those of the given categories. An anonymous caller is refused. `node(id)` also resolves one notification: `Notification` implements `Node` (`entityType` is always `notification`), and `node(id)` reads it through the same inbox read, so it returns the notice to its recipient as their inbox shows it and nothing to anyone else. All of them read the retained inbox below, so a filter or count never reads past it. The inbox is the caller's own; an anonymous caller gets an empty page. A notification's `actor`, `space` and `subject` are the first actor, space and post its payload references. When selected, the page reads them once for all its rows, each under the reader's own privileges, so an inline poll or document card needs no read per notification; one the reader cannot see is null. Only the page's first rows are read for cards: the extra row that tells whether a next page exists is not, and a page whose first rows name nothing reads no faces. The page (`NotificationInbox`) and its cards' faces (`ReadCardFaces`) stay two statements: the notification tables grow all the time, so they are vacuumed and analysed often, and each time PostgreSQL drops its cached plan of every statement that reads them; apart, only the small page statement is planned again. Go then decides from the faces' verdicts which fields each post shows, and the posts' content and documents are read in one statement per kind (`ReadPlainPostFace` or `ReadPostFace`, and `ReadDocumentFaces`). A post's content link is read with its file only when the selection names `Link.file` (or a facet), so a card, which selects no link field, reads no file. The card read is generated from the same face template as every other keyed face read (`ReadKeyedFaces`, `internal/adapter/postgres/page_queries/keyed_faces.gen.sql.in`), so each face is defined once; it leaves out only the parts a card page cannot use, which keeps its plan small, and a selection wider than the card's fields reads its faces with `ReadKeyedFaces`.

An inbox keeps the configured age and size (`core.notifications.inbox`, default 90 days and 100 rows per recipient). Intake keeps the size: after adding rows, it keeps each of those recipients' newest rows up to the cap. The sweep removes rows past the age and creates partitions ahead of time. The operator command `ops(command: "prune-notifications")` applies both limits to every inbox; it needs `PLATFORM_OPERATIONS_ADMIN` and records the two removal counts (outside the retention period, over the per-user limit) in an audit entry. A read of the inbox reads each distinct purpose of its retained rows once and checks all their sources in one authorization batch, so every page and filter of one inbox costs the same.

### Preferences

`notification_preference` stores a user's channel choice per purpose only where it differs from the purpose's defaults; an absent row means the defaults apply. Preferences are read at intake. Only users have preferences. A user writes them with `setSettings`, giving the user as `id`, `namespace: "core"`, `name: "notification_prefs"` and as `value` a map of purpose to channel booleans; the write needs `UPDATE` on the user and is a patch, so omitted purposes and channels keep their choice. A choice equal to the default deletes the row. An unknown purpose or channel, or a locked channel set away from its default, is refused.

### External delivery

`notification_delivery` is the work queue for email and push. Its key is `(outbox_id, purpose, destination_key, channel)`, so one fact produces at most one delivery per recipient, purpose and channel.

The delivery worker (`NotificationDeliveryWorker` in `internal/app/notification_delivery.go`) runs every second:

1. Claims one row, incrementing `attempts`. Before sending, the claim suppresses the row if its source row, its recipient or any actor it refers to no longer exists or is parked.
2. Sends through the channel's transport.
3. Records the result.

| State | Meaning |
|---|---|
| `sending` | Waiting for an attempt, in an attempt, or waiting to retry after `provider_failed` |
| `sent` | The provider accepted it; a read receipt's counts-only push records the outcome `counts_only` |
| `sent_unknown` | The attempt ended without a known result; it is retried |
| `suppressed` | Deliberately not sent: `source_or_actor_erased`, `source_removed` (a chat message removed, or the edit a push is about, removed before the push is claimed), `sender_erased`, `endpoint_gone`, `email_blacklisted`, `ring_ended` (a ring's push after the ring stopped) or `superseded` (a group chat's mention push or a chat digest's push queued before chat events became one push each) |
| `dead_letter` | Given up: `exhausted` (an e-mail's attempt limit, recorded with every attempt used; a push whose devices used their calls, all of them definitely failing; or a push still failing at its last claim with fewer calls made, as when a device has no configured sender or its devices cannot be read), `outcome_unknown` (a push given up after a call whose answer was never known) or `expired` (too old) |

The platform configuration sets the attempt limit (5 in the seed; the table allows at most 5) and the maximum delivery age (24 hours). An attempt with no recorded result after 10 minutes is reclaimed as `sent_unknown`. Reaching `sent`, `suppressed` or `dead_letter` clears the stored destination and rendered payload. A sweep deletes final rows by their own age, in bounded batches: dead letters after `retention.dead_letter_days` (7 days in the seed), sent push rows after the 30-day iOS badge window, and other sent or suppressed rows once they are older than the longest event lifetime, when no event can still be delivered. The transport receives a stable provider key derived from the row key, so a provider that supports idempotency keys can collapse a repeated send.

Transports are configured per deployment (`cmd/core/notification_transports.go`):

| Channel | Adapter | Package |
|---|---|---|
| Email | SMTP | `internal/adapter/smtp` |
| Push (browser) | Web Push | `internal/adapter/push/webpush.go` |
| Push (iOS) | APNs | `internal/adapter/push/apns.go` |
| Push (Android) | FCM | `internal/adapter/push/fcm.go` |

A Web Push endpoint and a Matrix push gateway are addresses a person chose, so Core follows no redirect from either: a 3xx answer is a failed send. It also dials them only at public addresses (`push.PublicClient`, with the check `publicnet.Control` that Kratos avatar pictures use too). The address actually dialled is checked after DNS, so a public name that resolves to a private address is refused too. Only public unicast passes: loopback, RFC 1918, link-local, carrier-grade NAT (100.64.0.0/10), unique-local (fc00::/7), unspecified, multicast, 0.0.0.0/8 and 240.0.0.0/4 are refused, as are their IPv4-mapped forms, and the client takes no proxy. A refused address is a failed send, never sent again by the resends below. APNs and FCM are fixed hosts and keep the default client.

Core refuses to start when a purpose bound to an active fact uses email and SMTP is not configured, or uses push and no push sender is configured. An email address on the block list is suppressed rather than sent. Setting `NOTIFICATIONS_DISABLED=true` (default `false`) stops notification creation: the intake consumer and the delivery worker do not start, and the outbox keeps feeding every other consumer.

### Push devices

`push_subscription` holds a user's devices: a declared transport, a unique endpoint, the Web Push key pair for browser subscriptions, a status (`active`, `disabled`, `expired`) and a last-active time. Clients manage them with `subscribePush`, `unsubscribePush`, `enablePush` and `viewer.pushSubscriptions`.

`transport` is `webpush`, `apns` or `fcm`, and an endpoint is at most 2048 characters. A browser endpoint must be an `https` address and carry `keys`: base64url values that decode to a 65-byte `p256dh` public key and a 16-byte `auth` secret ([RFC 8291](https://www.rfc-editor.org/rfc/rfc8291.html)). A native token (`apns` or `fcm`) carries no keys. Invalid keys return `VALIDATION` before the subscription is saved, and an endpoint already held by a device of the other class is refused as a conflict. Each user keeps at most `notifications.push.max_subscriptions_per_user` devices per class (20 in the seed, the user's decision quoted below); subscribing deletes the oldest others of that class. A Matrix pusher ([Messaging and Matrix](messaging-and-matrix.md#endpoints)) is outside this cap.

`unsubscribePush` disables a browser device (status `disabled`) and deletes a native one; with a Matrix device's token it deletes a native registration only if it is bound to that device, and answers `NOT_FOUND` otherwise. `enablePush` re-activates a disabled browser device and is refused for a native one. Parking a user disables its active devices.

A registration may name a native push app configured in `push_apps` (or `PUSH_APPS`, a JSON object of the same apps by id): an APNs app with its own topic, environment and team key, where a `voip` app takes calls only, or an FCM app. An unknown app, or one configured for another transport, is refused as `VALIDATION`. A native registration without an app is the Alkemio app, sent through the deployment's `APNS_*` and `FCM_*` settings. A registration made with a Matrix device's token belongs to that device: signing the device out deletes it, and one written after the sign-out is retired unsent. Each app may declare `push_types`, and the Alkemio app takes the top-level `push_types` (`PUSH_TYPES`). A push then goes only to the apps that list its type: `message` (it names a room), `activity` (any other notice) or `call` (a ring's call push, which only a configured voip or FCM app and a Matrix pusher take, from the same ring decision; the Alkemio app and browsers take none). An app without a list takes every type it can, and a type an app cannot take stops Core at startup. A `message` or `activity` push that no live registration on a platform (APNs or FCM) takes by its list goes to the person's other apps on that platform, so signing out of one app hands its pushes to the other; a call never falls back.

A browser subscription takes the pushes it always took, `activity` included, and a Matrix pusher takes only chat events, rings and a read receipt's counts, which no other registration takes. A read receipt that moves its reader's read position in a direct or group room sends each of their Matrix pushers their counts alone, with no event; it finishes as `sent` with the outcome `counts_only`, and a receipt that moves nothing sends nothing ([Messaging and Matrix](messaging-and-matrix.md#endpoints)). This is the user's decision of 2027-01-02 (D1), verbatim: "'Should reading a room clear the app-icon badge on your phone straight away' yes. Synapse and legacy did it right." The user decided on 2026-12-30 to keep browsers as they are. They had asked for activity pushes on mobile only ("in principal, for all activity stream, we need to have pushes only for mobile"), then narrowed it to "push is disabled ONLY if there is a messenger app". The server cannot tell whether a browser is on the same device as the messenger, so their final word was "then keep browser as is". A notice about one room is that room's `message` push, so a person with the messenger gets one push for it, as the user decided the same day: "but this is good. we do not want to have to pushes for the same event".

A configured app's push names no person and carries no message text or link. Its keys (`internal/adapter/push/structured.go`) are all JSON strings, on every transport:
- `type` (`message`, `activity` or `call`) and `purpose`, which for a chat event is `user_conversation_event`, or `mention` when a mention labels it;
- `room_id` and `event_id` when the push concerns one room (a ring always names its room and event);
- `notification_id` on an `activity` push: the id of the in-app inbox row the same notice created, which the app reads with `node(id)`. A digest of several notices, or a recipient who keeps no in-app row for the purpose, names none (the messenger team's contract, 2026-12-30);
- on a ring, the caller's Matrix user id (`sender_id`) and `has_video`, the string `"true"` or `"false"` (not a JSON boolean), from the ring's `m.call.intent`.

The app fetches a message or a ring through the Matrix API. Every APNs push carries `apns-topic` (the app's topic, or the Alkemio app's) and an `apns-id` derived from the delivery key. Only a chat push carries `apns-collapse-id`: its room ([Messaging and Matrix](messaging-and-matrix.md#mentions)). A chat push collapses by its room on every transport, so a device shows one notification per room and decides itself whether an update alerts again; this is the user's decision of 2027-01-02, verbatim: '"What's left on the server: just the collapse key per room." sounds good!'. Each transport carries the keys in its own form:
- An APNs alert app gets the keys at the top level, as strings, beside `aps`. `aps` holds a generic `alert` object, whose string `title` is `Alkemio` and whose string `body` is `New message` for a message, else `New activity`; the app's notification service extension replaces it. `aps` also holds `sound` (the string `default`), `mutable-content` (the number `1`), `thread-id` (a string: the room when there is one, else the push's tag, else its purpose) and, when the badge count is known, `badge` (a number). The top-level `unread_count` repeats the badge, also as a number. Its push type is `alert`, with no `apns-priority` or `apns-expiration` header.
- An APNs VoIP app gets the keys alone, as strings: no `aps`, so no alert, sound, `thread-id`, badge or `unread_count`. Its headers are `apns-push-type: voip`, `apns-priority: 10` and, when the ring states when it stops, `apns-expiration` at that time, in whole seconds rounded up.
- An FCM app gets a data-only message with no `notification` block. FCM data values are strings only: the keys, plus `unread_count` when the badge count is known (the badge as a decimal string, unlike APNs' number) and `tag` when the push has one. `android.priority` is the string `high` for a message or a ring and `normal` for `activity`. A ring that states when it stops sets `android.ttl` to the seconds left once the provider token is fetched, as a duration string such as `"30s"`; nothing else sets a time to live. Only a chat push sets `android.collapse_key`, its room, on the Alkemio app's FCM push as on an FCM app's.

A push delivery is sent to every active device of the recipient that takes it, each device on its own, so a device whose endpoint hangs holds back no other device and no other delivery; a device that fails with calls left is tried again on a later claim whatever the others did, and the push counts as delivered when at least one device accepted it, on this claim or an earlier one, even if that device's registration has been removed since. Each call to a device gets 30 seconds, including any wait for the provider's access token. Concurrent sends share one token fetch at a time: a wait that outlasts the 30 seconds is an unanswered call, and a send that stopped waiting starts no later fetch. A call whose outcome is unknown (a timeout, or no answer read) is sent again up to 3 times, each time over a new connection, so a stuck connection is not used again. Each device has 4 calls in all, whatever the claims that make them: each call is reserved in the delivery row (its `destination`, under the registration's binding, which is new at each registration of it) before it is made and its answer kept there after, by a keyed update of that device's entry alone, so a later claim neither resends to a device that took the push nor grants a device more calls; a call reserved but never answered, as when a process stops mid-call, is spent and counts as unknown. Another failure leaves the device's remaining calls to a later claim. When no device accepted and the devices used their calls, the push is given up for good: as `dead_letter` with outcome `outcome_unknown` when any call's answer was never known, even if a ring ended meanwhile or that device's registration is gone since, or with `exhausted` when every call definitely failed, which also wins over a ring another device stopped sending because it ended; the delivery worker does not send it again. Each push is sent and finished on its own, apart from e-mail, which is sent in turn. The claim count (`attempts`) counts claims, not calls. The user decided this on 2026-12-30: "(B) Send each push independently.", "30 seconds per attempt, 3 resends, then give up.", and, on why a resend takes a new connection, "it might be not push service, but network connection, temporary whatever". E-mail keeps its retries. How a device is found gone depends on its transport (`internal/adapter/push/`): Web Push treats `404` and `410` from the endpoint as gone, and the browser device becomes `expired`; feedback applies only to the binding the send read, checked on the row as it is when written, so a registration bound again meanwhile (by another person, on another device or for another app, with new keys, or the same device renewing it) stays; APNs treats `410`, or `400` with reason `BadDeviceToken` or `DeviceTokenNotForTopic`, as gone, and the native device is deleted. FCM recognises no gone answer: any non-success is a provider failure, and the device stays. The delivery's result combines its devices (`cmd/core/notification_transports.go`): a provider failure on a device with calls left makes it a failure, retried on a later claim, even beside a device that took it, which then makes it `sent` at the last claim; a device with no configured sender holds back no push another device took; once no device has calls left, any device that accepted makes it delivered; a failure still there at the last claim beside a call whose answer was never known ends as `outcome_unknown`, not `exhausted`; when every device is gone, no device takes the push, or the recipient has no active device at all, it is suppressed as `endpoint_gone`, without a retry. A ring is not sent to a device once it has stopped ringing, checked again after each provider's token is fetched, and a ring that reached no device for that reason is suppressed as `ring_ended`. Browser devices that are expired or inactive for the configured period (30 days) are removed by the sweep; the sweep never reads native devices or `disabled` browser devices.

No per-minute limit holds a push back: every push is sent. The user decided this on 2026-12-30, with the device cap of 20 and the keyword cap ([Messaging and Matrix](messaging-and-matrix.md#endpoints)), verbatim: "\" cap keyword rules at 100 × 255 characters, 20 push devices per person, and drop the 10-per-minute push throttl\" sounds reasonable".

The stored push payload is `{title, body, url}` with an optional `tag`, all strings. A notice about one room also stores `room` and `event`, a notice with an in-app row of the same purpose that row's id as `notification_id` (each a UUID string), and a ring its caller, video flag and end; the configured apps' keys above are built from them. A chat event's push stores a title and body naming the chat and its sender, its room, its event (an edit's own id for an edit), its room id as its `tag` with `collapse` true, `high`, true when the recipient's rules sound or highlight it, and `purpose` `mention` when a mention labels it ([Messaging and Matrix](messaging-and-matrix.md#mentions)); a read receipt's counts-only push stores empty strings alone. A callout reaction carries `SPACE_COLLABORATION_CALLOUT_REACTION:<post id>`.

Web Push sends the stored payload as it is, `room`, `event` and `notification_id` included, with a time to live of four weeks and no `Topic` or `Urgency` header; the service worker applies the tag. The Alkemio app's registrations keep their earlier forms:
- On FCM it gets a notification message: the title and body as the strings of its `notification`, the string `url` in `data`, and the tag as the Android notification tag (a string), so a newer push with the same tag replaces the older one. It sets no priority and no time to live.
- On APNs it gets `aps` with the title and body as the alert's strings and the badge as a number, plus the string `url`, and no sound. Only a chat push carries a collapse identifier, `apns-collapse-id` set to its room, so iOS replaces that chat's earlier push; no other push replaces an earlier one.

The badge is the number of `sent` push deliveries to the recipient since the last `resetPushBadgeCount`, within the 30-day window, counting the push being sent; a read receipt's counts-only push (`counts_only`) raised no alert and is not counted. It is an APNs push's `badge` (a number) and a configured app's `unread_count` (a number on APNs, a string on FCM), and a push goes without it when the count cannot be read. Core sets no payload size limit and does not truncate a payload.

## Contribution events

When `ELASTIC_INDEX_ACTIVITY_NAME` is set, the `reporting` capability (`internal/reporting`) writes contribution documents to that Elasticsearch index. It consumes `member.joined.v1`, `post.published.v1`, `post.response.created.v1`, `post.gallery_image_added.v1`, `post.poll_voted.v1`, `post.poll_edited.v1`, `chat.message.changed.v1`, `activity.subspace.created.v1`, `activity.calendar.event.created.v1`, `space.content_edited.v1` and the document usage facts `document.opened.v1`, `document.viewed.v1`, `document.edited.v1`, `document.office_created.v1` and `document.office_replaced.v1`.

Configuration is checked at startup. The index name must match `^[a-z0-9][a-z0-9._-]*$`. `ELASTICSEARCH_URL` (an absolute `http` or `https` URL without credentials, query or fragment), `ELASTICSEARCH_API_KEY` and an explicit `ENVIRONMENT` are required: Core's own default environment is deliberately not used, since it names the documents' environment. `ELASTIC_TLS_CA_CERT_PATH` optionally names a PEM file to trust. A write has a 10-second timeout, and a document's `@timestamp` is the time it is written.

Each fact maps to one or more typed documents such as `SPACE_JOINED`, `SUBSPACE_CREATED`, `CALLOUT_CREATED`, `CALENDAR_EVENT_CREATED` or `POLL_VOTE_CONTRIBUTION`, carrying the subject id and name, the space, the author fields, the environment and a timestamp. Names and types come from the snapshot frozen into the payload at enqueue time, not from current state, so a later rename or deletion does not change what is reported.

Every document has a deterministic id (`phoenix:<environment>:<key>:<type>`), where `<key>` is the outbox row id, except that a published callout is keyed on its post so a re-publication is refused as already written; a whiteboard or memo contribution adds `:<actor id>`. It is written create-only. A conflict answer means it was written before and counts as success, which makes redelivery safe.

## Search

### A rebuildable projection

The search index holds nothing that is not derived from PostgreSQL. Every write to it starts by re-reading the current state of the entities involved, so a fact only says *what to look at*, never *what to write*. Consequences:

- duplicated and reordered messages converge on the same index content;
- index writes carry no version;
- deleting the index loses nothing: a full pass rebuilds it from the database.

Search is on when `ELASTICSEARCH_URL` is set; core then also requires `COLLAB_EDIT_URL` and `FILE_INTERNAL_URL`, the private addresses it reads document text from, and refuses to start without them. The client (`internal/adapter/search/index.go`) uses an optional API key (`ELASTICSEARCH_API_KEY`) and an optional CA certificate (`ELASTIC_TLS_CA_CERT_PATH`) as the only trust root. Every call has a 10-second timeout and client retries are disabled. Building the client contacts nothing, so core starts and serves while Elasticsearch is down.

Writes and reads use different names (`internal/adapter/search/alias.go`):

| Name | Use |
|---|---|
| `phoenix-entities-v<mapping version>` | The physical index for the compiled mapping. Every write, count and sweep goes to it. |
| `phoenix-entities` | An alias with exactly one target. Every query reads through it. |

The mapping version is `3`, so the compiled index is `phoenix-entities-v3`. On first use core creates the physical index and, only when the alias does not exist, points it at `phoenix-entities-v1` if that index exists and at the compiled index otherwise. Startup never moves an existing alias: it moves to the compiled index only at the end of a full pass (see [Full pass and reconcile](#full-pass-and-reconcile)), so queries keep reading the previous index while a new one fills. Core never deletes an earlier index. `deploy/elasticsearch/search-api-key.json` is the API key definition: `manage`, `read` and `view_index_metadata` on the alias and the earlier indices, and `create_index`, `index`, `delete` and `maintenance` as well on the current one.

### What is indexed

The mapping (`internal/adapter/search/mapping.go`) is strict — unknown fields are rejected:

| Field | Type | Content |
|---|---|---|
| `id` | keyword | Entity id; also the document id |
| `entity_type`, `kind`, `position` | keyword | Type, post or document kind, and `callout` or `response` |
| `depth` | byte | For a space, the number of spaces above it |
| `ancestors` | keyword | Ids of every ancestor |
| `stage_id` | keyword | The stage of the containing callout |
| `display_name`, `tagline`, `description`, `location`, `tags` | text | Profile text; `display_name`, `tagline` and `description` are each truncated to 32 KiB, `location` and `tags` are not |
| `why`, `who` | text | A space's purpose texts, each truncated to 32 KiB |
| `content` | text | The body of a document, or the text of a chat message (a message's text is truncated to 32 KiB) |
| `message_ts`, `message_revision` | long, keyword | For a chat message: its timestamp and the id of the revision whose text is indexed |

Which entities are indexed is declared by the seeded `search_categories` choice set. Each category is a set of `(entity type, kinds, position)` tuples:

| Category | Indexed |
|---|---|
| `spaces` | Spaces |
| `collaboration-tools` | Posts placed directly under a space (callouts), of the listed kinds |
| `framings` | Content documents of a callout |
| `contributions` | Text posts under a callout, and the content documents of any post under a callout |
| `contributors` | Users and organizations |

An entity is not indexed when it is a `tombstone`, is template-authoring content, has a type excluded from search listing, is a user with a service profile (for the types that exclude those), or matches no tuple. For spaces and actors the indexed text fields are fields their public face discloses. A space removed with `deleteSpace` keeps its `space` type under the tombstones umbrella ([Data model](data-model.md#the-tombstones-umbrella)); search never shows it, because a hit is shown only to a reader with a privilege on it, and nobody holds one below the umbrella.

Two kinds of entry are indexed outside the categories:

- **Templates.** A template whose parent is an innovation pack gets an entry with its template kind, the pack as its only ancestor, and its name, description and tags. The GraphQL `search` query never returns these; the MCP template search reads them.
- **Chat messages.** A text or media message of a room gets an entry of type `message` with the room as its only ancestor and the current text (the latest edit, when there is one) as `content`. A redacted message, a message without text and a message of a template-authoring room have none. Message search on the Matrix client API reads them.

#### Document bodies

The `content` of a document entry is read, at indexing time, from the service that owns the body (`internal/search/document_text.go`):

| Document | Source | Limit |
|---|---|---|
| Memo (`richtext`) | Collaboration, `GET /internal/memos/{id}/markdown`: the saved memo as Markdown | 32 KiB |
| Whiteboard (`excalidraw`) | Collaboration, `GET /internal/whiteboards/{id}/search-text`: the text elements of the saved scene, deleted ones left out (`cmd/collaboration/internal/domain/service/whiteboard_search_text.go`) | 32 KiB |
| Office document or PDF | File, `GET /internal/blob/{hash}/search-text?mime=`: text extracted from the stored file (`cmd/file/document_search_text.go`) | 1,000,000 UTF-16 code units |

File extracts text from PDF (`application/pdf`), CSV, RTF (`application/rtf` and `text/rtf`), Word, Excel and PowerPoint (`.docx`, `.xlsx`, `.pptx`) and OpenDocument text, spreadsheet and presentation files (`.odt`, `.ods`, `.odp`). A source file over 15 MiB or of another type has no body text; the older binary Office formats answer 415. Each read has a 5-second timeout. A body that cannot be read is indexed as empty and the entry itself is still written. A `404`, `413` or `415` answer is silent; a warning is logged only for a transport failure or any other status.

### How facts keep the index current

The `search` capability is bound to `entity.changed.v1`, `space.created.v1`, `activity.subspace.created.v1`, `post.published.v1`, `post.response.created.v1`, `identity.registered.v1`, `document.deleted.v1`, `chat.message.changed.v1` and `chat.message.text.changed.v1`. `search.Keys` turns a message into reconcile targets:

- creation facts name their aggregate **and its subtree**;
- the two chat kinds name the message in their payload;
- `entity.changed.v1` names the subjects in its payload, some flagged as subtrees;
- any other bound kind names its aggregate.

`Service.Reconcile` (`internal/search/search.go`, planning in `internal/search/reconcile.go`) then, for the distinct targets of a coalescing window:

1. reads the targets from the database in one query;
2. for a target that is gone or a tombstone, deletes its entry and every entry naming it as an ancestor;
3. for a target that exists but is no longer indexable, deletes its entry, and sweeps its descendants if it had one;
4. otherwise writes its entry and, for a subtree target, the entries of all its current descendants;
5. for a message target, writes the entry of its current text, or deletes the entry when the message has no searchable text left;
6. sends writes and deletes through the bulk API in requests of at most 500 actions and about 16 MiB, checking every item.

A document's entry follows its body: a committed collaboration save of a memo or whiteboard, and a new stored version of an office document or PDF, each enqueue `entity.changed.v1` for the document.

A message is acknowledged only when every target it named succeeded. A rejected item, a failed request or a `429` fails the affected messages, which follow the normal retry and quarantine path.

A build-time gate, `tools/gates/check_search_facts.py`, keeps the fact coverage complete. It finds every SQL write to a column the index holds (profile text, labels, an entity's parent or type, a post's stage or kind, a document's role, type, content file or content version, a file's content hash) and requires a row in `tools/gates/search-facts.tsv` naming either the fact that write enqueues together with the test proving it, or a listed exemption reason.

### Full pass and reconcile

A full pass is the outbox command `search.reindex.v1`, handled by the `search-reindex` consumer (`internal/search/pass.go`), whose acknowledgement wait is 30 minutes (set in `cmd/core/outbox.go`):

1. page through every entity of an indexed type and every template in the database, 500 ids at a time, and write the entry of each indexable one;
2. page through every message, 500 ids at a time, and write the entry of each one that has searchable text;
3. page through every entry in the index, 1,000 at a time, and delete those whose entity or message is absent or no longer indexable;
4. publish: if the alias `phoenix-entities` already serves this index, stop. Otherwise refresh the index (a failed shard is an error) and move the alias from the previous index to this one in one alias update. A publish fails if the alias has more than one target.

The pass runs beside the incremental consumer and is safe to repeat. It is enqueued from three places:

| Trigger | Detail |
|---|---|
| Empty or unpublished index | On first use, core ensures the index and the alias exist and, if the index holds no entries or the alias does not point at it yet, enqueues a pass |
| Schedule | Every day at 02:00 UTC (`runSearchMaintenance` in `cmd/core/search.go`) |
| Operator | `ops(command: "reindex")`, which requires `PLATFORM_OPERATIONS_ADMIN` on the platform and writes its audit entry in the same transaction as the command. When search is off it still writes the audit entry, enqueues nothing and reports not-OK |

A changed mapping changes the index name, so a new mapping version starts from an empty index and fills itself by the same pass, while queries are served from the previous index through the alias until the pass publishes. An existing index whose stored mapping differs from the compiled one is not written to.

### Querying

The `search` query takes a `SearchInput` (`internal/adapter/graphql/schema/search.graphql`, `internal/app/search.go`) returns one bucket per requested category, in seeded order.

- Input: 1 to 5 terms of at most 128 characters; optional `scope` (a space), `stage`, `categories` (their wire names: `spaces`, `collaboration-tools`, `framings`, `contributions`, `contributors`), `types` and `cursors` (a map from category to its cursor); `size` defaults to 4, and `size` times the number of categories is at most 40.
- `types` takes `SearchResultType` values: `SPACE`, `SUBSPACE`, `CALLOUT`, `POST`, `WHITEBOARD`, `MEMO`, `COLLABORA_DOCUMENT`, `USER`, `ORGANIZATION` (`internal/app/search_types.go`). A type only narrows a category's declared tuples and never adds to them: `CALLOUT` and `POST` select posts by position, `WHITEBOARD` and `MEMO` select those document kinds, `COLLABORA_DOCUMENT` selects every other document kind, and `SPACE` and `SUBSPACE` select spaces by depth. A category that none of the given types applies to is left unrestricted.
- Terms are matched as plain text with a `multi_match` of type `most_fields` over display name (weight 3), tags (weight 2), tagline, description, location, content and a space's purpose texts. They are never parsed as a query language.
- Elasticsearch returns up to 1,000 ranked candidate ids per bucket and no content.
- The database then judges every candidate as the requesting actor in one evaluation: `READ_META` on a space or actor candidate; for content, `READ` on the candidate and on each of its ancestors. Only admitted candidates are returned, and paging and totals count admitted candidates only. A total is answered with a `scope` too: it counts the admitted candidates under that scope, and for a contributor bucket those who hold the scope's entry role. A `scope` or `stage` the caller cannot read answers as one with no matches.
- Returned hits are rendered from the database, not from the index. A second index query supplies the matched terms. A hit's `score` is 1 divided by its position among the bucket's entries the caller may read, so it reflects the admitted order, not the index's relevance score.
- Bucket cursors are sealed and bound to the request's terms, scope, stage, types and category.

At most eight searches are evaluated at once per core process, and the index work of one request is bounded to five seconds. When search is off, the index is unreachable, or the deadline passes, the query fails as unavailable; it does not return a partial answer.

### Search through MCP

Two MCP tools read the same index (`internal/adapter/http/mcp_search.go`, `internal/adapter/http/mcp_templates.go`, `internal/app/search_mcp.go`):

- `search_content(query, limit)` splits the query into at most five terms and runs the search above over every category as the calling actor. A bucket holds at most 8 hits (40 divided by the five categories), fewer when `limit` is lower. It returns one list of matches ordered by score, each with a type (`space`, `subspace`, `callout`, `post`, `memo`, `whiteboard`, `collabora_document`, `user`, `organization`), id, display name, the containing space and callout when the caller can see them, and a URL.
- `navigate_templates` with `action: "search"` ranks templates by name, description and tags, optionally within one innovation pack or one template type; `limit` defaults to 20 and is held between 1 and 50. A hit is returned only when the caller has `READ` on both the template and its pack, and only templates of listed packs are returned. It answers as unavailable until the alias points at the compiled index.

### Message search

`POST /_matrix/client/v3/search` serves Matrix message search from the same index (`internal/adapter/matrixclient/search.go`, `internal/app/native_message_search.go`); see [Messaging and Matrix](messaging-and-matrix.md#message-search).
