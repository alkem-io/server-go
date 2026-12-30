# Table proofs

`cmd/tools/check-types` (`make check-types`) counts the tables in `db/schema.sql` and `migrations/` and
compares them with the baseline `db/type-counts.json`. A table that is in neither the baseline nor this file
fails the check. The tool reads this file's `## <table>` headings (a lowercase table name alone on the line)
and nothing else. Keep those headings as they are. Every current table is also in the baseline, so today the
gate passes on the baseline alone; the sections are the written argument. `scripts/check-sql-actors.py` also
reads this file (see [Bound viewer SQL entry](#bound-viewer-sql-entry)).

A new table needs a written argument that the need is not met by an existing carrier: a registry row, a
choice set and labels, a link role, a room, a settings key, an attribute, a blueprint field, an
`entity_reference` row or a config-table row. [docs/data-model.md](../docs/data-model.md) describes the
carriers. One `## <table>` section per table, a few lines, answering:

- sorted / filtered / joined by it? → column, not attribute
- needs FK integrity or a navigable id? → row / entity
- aggregated (counts, sums)? → typed row
- authorization differs from its container? → entity
- has a lifecycle / state machine? → column with `lifecycle_state` and `lifecycle_transition` rows
- otherwise → attribute; do not add the table

Transaction-scoped temporary tables (`CREATE TEMP TABLE ... ON COMMIT DROP`) are not part of the schema and
are not counted.

Some sections below are not tables. They cover columns, functions and GraphQL types and record why each
needed no table.

## condition_group
A condition is a group of predicates with one identity. Criteria, grant rules, inheritance rows, implications
and path steps reference the group by foreign key. A settings key or a row of another registry cannot give
that shared identity and FK integrity.

## predicate
One condition term: a node selector (self, exact resource or edge), a fact name and a typed value set. Terms
belong to a group by foreign key and their shape is enforced by CHECK constraints. Typed rows replace JSON
condition expressions.

## criterion
A reusable typed match of subject and resource, referenced by grant rules and eligibility rules. Its identity,
its condition foreign key and its mutually exclusive selector constraints need a relation. A label, link or
attribute cannot enforce that grammar.

## criterion_requirement
A directed relation between two criteria, with a composite primary key, two foreign keys and a no-self CHECK.
It is not a content hierarchy and not a navigable entity.

## grant_rule
A typed grant: target (type, kind or one entity), criterion, privilege, cascade flag and optional condition.
The target entity, criterion and condition are foreign keys. `target_type` is the `authz_entity_type` enum and
has no foreign key to `entity_type_config`; the same holds for `inheritance`, `implication` and
`eligibility_rule`.

## inheritance
One row selects a declared edge, a typed target and the privileges excluded from inheritance. The target and
the condition are foreign keys, and rule selection is indexed. The row is separate from the entity tree it
consults.

## implication
A typed source privilege → output privilege relation, scoped to a target and an optional condition. A relation
keeps selector and FK integrity; code or enum names would not.

## eligibility_rule
Joins a typed subject selector, a typed target selector and a criterion. It has no privilege and no
`target_id`: an eligibility rule is declared per type or kind only. Sharing `grant_rule` would need nullable
privilege columns and weaker constraints.

## authz_path_step
A relation that a rule names is an ordered walk. Each step is a tree step, the creator, a declared
`entity_reference` role or a credential role, with a direction, a pick, a repeat flag and optional origin and
while conditions. The evaluator joins and orders by `(relation, variant, ordinal)`, which is the primary key.
Steps hold foreign keys to `condition_group`, `entity_type_config` and `attribute_type`, so a step cannot be
orphaned when a declaration changes, and a choice, label, setting or attribute cannot hold them. A column on
a rule table would repeat a variable-length list on every rule that names the relation. The rows are
declarations seeded with the schema; they have no lifecycle and no authorization of their own.

## fact_type
One row per fact and entity type allowed to carry it, with that type's optional default. The allowed pairs are
rows because an array cannot be a foreign-key target. `value_kind` is the fact's one declared value kind; it is
part of a unique key so that `entity_fact` can reference it.

## entity_fact
The one place for every fact a rule reads: one narrow typed row per `(entity, fact)`, which is the primary key.
Values are per entity, so this is not a registry row, and `entity_attribute` holds JSON. One JSON column per
entity would be parsed on every check; one column per setting per type would make the evaluator name tables.
Composite foreign keys `(entity_id, entity_type) → entity` and `(fact_id, entity_type, value_kind) → fact_type`
admit only declared facts with a value of the declared kind. `value_kind` is generated from the value.

## Relations the rules follow: existing rows suffice
There is no `entity_relation` table. The tree is `entity.parent_id`, `NOT NULL REFERENCES entity(id)`. The
platform is its own parent; one CHECK, `(parent_id = id) = (entity_type = 'platform')`, and a unique index
allow exactly that row. Every upward walk stops where `parent_id = id`.

A real reference is a foreign-key column that rules read as a declared path: `agent.knowledge_entity_id`,
`organization.verified_by`. Any other relation is an `entity_reference(owner_entity_id, target_entity_id, role,
sort_order, created_at)` row whose role is a declared `entity_reference.role` attribute row. A membership
request's tree parent is its resource; `parent_request_id` is the request chain.

## Umbrella nodes and rooms: existing rows suffice
`messaging`, `ai_server` and `licensing` are entity types without a specialization table. Each is a plain node
under the platform that carries the grants of its function. AI personas are entities under the `ai_server`
node. There is no conversation table: a direct or group conversation is a `room`, and every room kind uses the
same `room` table. See [docs/messaging-and-matrix.md](../docs/messaging-and-matrix.md).
The fourth umbrella node, `tombstones`, likewise needs no table: one entity type and one seeded instance under the platform,
carrying no grants and parenting deleted spaces.

## storage_target
Config rows: one per durable storage target, with adapter kind, endpoint, bucket, read priority and enabled
flag. Adding a target is a row. See [docs/files-and-documents.md](../docs/files-and-documents.md).

## blob
Identity of immutable content. `file` rows in different buckets share one blob through `file.content_hash`, and
replication is per blob. It is referenced by foreign key and its size is aggregated, so it is a row.
`blob.name` is the storage name, unique and separate from the content hash.

## blob_replica
One row per `(blob, target)` with state (`pending`, `present`, `failed`), attempts and timestamp. It is the
work queue of the file service and the source of replication lag. Ordered, aggregated and stateful, so a
table.

## lifecycle_state
Registry rows: the states of every lifecycle machine, keyed by `(kind, state)`. A new state is a row, not an
`ALTER`. `lifecycle_transition` references states by foreign key on both ends. The row carries the `initial`
and `principal` flags and an optional effect; states implied by transition rows alone could not carry them.

## Assistant capability selections: existing rows suffice

An agent's capability selection is a set of `label` rows: `entity_id` is the agent and `value_id` references a
`choice` of the `core/assistant_capabilities` choice set. Both columns are NOT NULL and the unique index on
`label` permits one selection per entity and choice. An absent selection means the capability is off. No
boolean, JSON mask, table or column is needed.

## columns

`check-types` does not count columns. Columns added to rule and registry tables are listed here with the
reason they are columns and not tables or JSON keys.

- `entity_type_config.listing_exclusions`, `service_profile_listing_exclusions`: typed arrays naming the
  listings a type is left out of.
- `entity_type_config.api_key_live_cap`: required integer per actor type. Zero refuses minting. The registry
  stores attribute values as JSON and choice values as text, so neither gives a typed integer.
- `entity_type_config.lifecycle_bindings`: typed array that selects a lifecycle machine per state column and
  kind. One specialization (membership request) has several machines, which a single per-type value cannot
  select.
- `entity_type_config.admin_list_privilege`: one privilege per type that gates its admin list; NULL for a type
  without one. A CHECK keeps the value out of the JSON options.
- `membership_request.invited_to_parent`: nullable boolean. A CHECK requires a value on invitations and NULL
  on applications and offers. It is a decision input, so it is typed and not a JSON key.
- `entity_actor_attribute.state_key`: lets one actor hold several instances of one state kind, for example
  Matrix devices. The empty default keeps singleton state. A per-device table would repeat the same carrier.
- `user.email_verified`, `user.terms`, `user.password_credential_updated_at`: typed projections of the
  identity provider's state, read with the user.
- `attribute_type.governs`: whether a value schema applies to registry options, a stored value or an emitted
  payload. A constrained column makes the target enforceable without a second registry.
- `message_budget_usage.last_claim_at`: a minimum interval needs the last admitted time. `used` counts units
  and `window_start` identifies the window, so neither can hold it. NULL for fixed-window rows.
- `credential_allowed_role.acts_for`: holding the role on an actor expands that actor into the holder's
  principals. `principal_roles` limits which roles can use a credential held by that actor. They are two
  directions, so one boolean cannot express both.
- `credential_allowed_role.parent_types`: nullable array of allowed parent types, part of the unique key. It
  tells a top-level space row from a subspace row.
- `credential_allowed_role.requires_same_role_in_parent`: typed boolean. Whether a role requires the same role
  on the parent resource is a property of the role row.
- `credential_allowed_role.requires_entry_role`: the role a holder must also hold on the same resource.
- `credential_allowed_role.blocked_settings`: content markers that prohibit holding the role. One typed array
  on the role declaration; a CHECK forbids `min_holders` when it is set.
- `credential_allowed_role.count_scope`: whether `max_holders` is counted per actor type or across the role.
- `credential_allowed_role.grant_privilege`: the privilege needed to grant the role.
- `file.attachment_state`: records first attachment (`never`, `attached`), so the upload sweep takes only
  never-attached files. A partial index serves the sweep.
- `file.owner_entity_id`: the file's one owner, nullable, `ON DELETE RESTRICT`. The file READ verdict joins by
  it and it needs FK integrity, so it is a column on `file` and not a join table. NULL means never attached
  or released.
- `outbox.redelivery`: transport retry generation. An operator replay re-targets the original row
  (`Nats-Msg-Id = <id>:<redelivery>`) instead of inserting a wrapper row or using a replay table.
- `outbox.correlation_id`: carries the request trace through relay restarts and broker retries. It belongs to
  the transport row because payload fields describe the business event. NULL for background work.

The `core/matrix_device` actor-state attribute uses the keyed carrier above: the entity and the actor are the
effective actor and `state_key` is the device id. `message_assert_device_binding` checks it for message
writes. No device table exists. See [docs/messaging-and-matrix.md](../docs/messaging-and-matrix.md).

### Invitation capacity outcome on credential_allowed_role

`invitation_capacity_outcome` is one nullable column on the role row, typed
`authz_membership_invite_outcome`. NULL declares no invitation reservation. Role labels cannot carry a
per-rule result, a table is unnecessary and a JSON lookup would add an untyped declaration surface.

### post_kind.options

Content selection is declared per kind: link and CTA share one content table but select different link roles.
One `options` column on `post_kind` holds kind-level declarations as keys, without a second registry or
table.

### Lifecycle transition authorization

`lifecycle_transition` declares, per edge, how the transition is admitted (`control`) and the privilege it
needs when admission is by privilege. The application checks the verdict and applies the transition in one
transaction.

## coverage_surface_values

Not a table. `RecentSpace { space, lastParticipatedAt }` pairs a readable space with the viewer's own latest
participation time; putting that viewer-specific value on `Space` would hide its scope. `PostOrder` is the
closed ordering enum for post lists; a free string would lose schema validation. Both read existing columns.

## actor_fact_reference_indexes

Not a table. `outbox`, `activity`, `notification`, `notification_delivery` and `message` each have a GIN
expression index on `payload #> '{refs,actors}'` (`jsonb_path_ops`). It finds every retained fact that refers
to an actor. A second column would duplicate the payload and a reference table would add write fan-out and
another deletion lifecycle.

## Blueprint initialization: existing rows suffice

No table or column. Artifacts that a blueprint carries reuse `file` and `blob` rows, each owned by its
document through `file.owner_entity_id`.

## live_credential

No relation of this name exists in `db/schema.sql`. Whether a credential is live is computed from the
`credential` row (`expires_at`) and the holder's lifecycle state by the authorization functions. See
[docs/authorization.md](../docs/authorization.md).

## template_kind
Registry rows: a template kind selects either a structural body root type, a named section or a named choice
set (exactly one, by CHECK), plus picker constraints. `body_root_type` is a foreign key to
`entity_type_config`. `post_kind` classifies post framings and `attribute_type` classifies attributes; neither
classifies template bodies. A new template kind is a row.

## template_slot
Registry rows: a default slot binds an owner type, a template kind, an optional level, an owner-root flag and
the slot it inherits from. The typed foreign keys cannot be expressed by a freeform setting. It is separate
from `template_kind` because many slots use one kind.

## stage_template_default
A stage's default post template is a real reference from a stage (a `choice`) to a `template`. Both columns
are NOT NULL foreign keys, and the row exists only while the stage has a default. `entity_reference` cannot
carry it because a stage is a choice, not an entity, and an attribute would hold the template id in JSON.

## template policy columns
- `entity_type_config.allowed_in_template`: whether a type may appear in a template body. It is independent of
  the hierarchy rows and defaults to false.
- `template.captured_at`: when the template's body was captured.
- `space.origin_captured_at`, `post.origin_captured_at`: which capture an independent copy used, beside
  `origin_template_id`. Deleting the template does not rewrite it.
- Outbox payload declarations carry `template_scope` (`construction` or `product`) in their existing options.
  A trigger rejects a missing or invalid scope.
- `entity.authoring_scope_id`: cache of template position, NULL for live entities and owned by a trigger. It
  bounds the "is this inside a template" check to one primary-key read instead of an ancestor walk.

### Document types and response-policy options

`entity_type_config.options.document_types` on the document type is the one map from document type to engine.
`post.response_policy.allowed_document_types` is a policy key checked when a response is created. Both are
declarations in existing JSON carriers; no table or column.

### entity_type_config default bucket config

Each entity type row carries the defaults for buckets its entities own: `default_allowed_mime` and the
`storage.default_bucket.max_file_size` option. A `storage_bucket` row has its own NOT NULL `allowed_mime` and
`max_file_size`, copied from the owner type when the bucket is created. A later change to a type's default
does not reach existing buckets. Quota stays per bucket.

### post_kind.options.edit_schema

The schema for content edits is a key on the existing kind declaration. Only the declared fields are editable.
No table or column.

### Canonical input schema rows

`post_kind.options` carries `max_per_contributor_default`. `attribute_type.value_schema` rows own the schemas
for post settings, response policy, choice-set settings and form answers. No table or column.

### link.file_id bucket confinement

The trigger `link_z_file_bucket` runs on insert and on a change of `file_id` or `owner_entity_id`: an
authorizing link may only point at a file in the owner's bucket (AKF01). `file_id` stays optional. No new
carrier or column.

### Write narrowing and classification instance settings

Handle-rename requirements are keys of `entity_type_config.options`. Whether users may write or see links of a
role is the typed `link_behavior` on the `attribute_type` row of that link role. No table.

### Authorizing carrier admission

`file.owner_entity_id` names the one owner whose READ decides who may read the file's bytes; `file_read_set`
computes the verdict. `file.attachment_state` records first attachment for the upload sweep, and
`entity_type_config.file_staging_grace_seconds` is the staging grace. An index on `file(content_hash)` serves
lookups of readable copies of the same bytes across buckets.

## message_budget_usage

One counter per declared budget and scope is the authoritative admission state; a claim in a new window
restarts the count in place (#416). A registry row declares the rule but cannot store a changing count, and an
attribute would need an entity per scope. The row holds `budget_id`, `scope_id`, `window_start`, `used` and
optional `last_claim_at`; it stores no email, no payload and no foreign key. The primary key
`(budget_id, scope_id)` serializes competing admissions through a conditional upsert.

## notification_delivery
One attempt state per source fact × purpose × destination × channel, independent of the inbox read state. The
row keeps the per-destination outcome, attempts and rendered payload across retries.

## notification_preference
One row per user × notification purpose with the in-app, e-mail and push choices. Columns on `user` would need
one column per purpose and channel and a migration per new purpose. `entity_attribute` would make preferences
one JSON document per user. `purpose_id` is a foreign key to the purpose's `attribute_type` row.

## UploadToken
GraphQL type, not a table. The `requestUpload` result carries the signed upload URL, expiry and size ceiling
together. It is a short-lived capability and is not persisted. A `File` cannot represent bytes that have not
been uploaded.

## graphql_native_comments

Not a table. `Room`, `RoomKind` and `RoomCan` (`internal/adapter/graphql/schema/native_comments.graphql`)
project the existing room identity, its kind and the action verdicts the comment UI needs. No storage is
added.

## BlueprintOmission

GraphQL type, no storage. A copy receipt names what a copy left out, by blueprint-local path.

## BlueprintOmissionCode

GraphQL enum, no storage. The closed set of omission reasons.

## BlueprintResult

GraphQL type, no storage. One intent returns its affected node and the omission receipt together.

## CreateSpaceInput

GraphQL input, no storage. One request carries the destination, the blueprint and the optional plan.

## DocumentSession

GraphQL type, no storage. Opening a document returns one expiring editor capability with its transport URL.

## DocumentSessionKind

GraphQL enum, no storage. Tells WOPI from COLLAB so the client selects the editor protocol.

## EntitlementAvailability

GraphQL type, no storage. Limit, usage and remaining capacity of an entitlement.

## EntitlementCreationKind

GraphQL type, no storage. Associates a creation kind with the entitlements that permit it.

## EntitlementInfo

GraphQL type, no storage. One declared entitlement and its scope; the registry stays the storage.

## InviteInput

GraphQL input, no storage. One invitation intent with actor or e-mail targets, roles and an optional message.

## InviteOutcome

GraphQL type, no storage. An invitation batch returns one outcome per target, so mixed results stay visible.

## InviteOutcomeKind

GraphQL enum, no storage. The closed set of invitation outcomes.

## Member

GraphQL type, no storage. Joins an actor with its roles on a resource. Membership is stored as credentials.

## MembershipResult

GraphQL type, no storage. The result of a membership intent.

## RolePolicy

GraphQL type, no storage. Exposes the declared role policy that the client needs to render membership choices.

## Room

GraphQL type, no storage. Projects the existing `room` row.

## RoomCan

GraphQL type, no storage. The room action verdicts as booleans.

## RoomKind

GraphQL enum, no storage. The declared room kinds.

## kratos_outbox

A table in the Kratos database, not in `db/schema.sql` and not counted. `cmd/kratos-capture` installs it. A
change hint must commit in the same transaction as the Kratos identity write. A core table lives in another
database and cannot give that atomicity. See [docs/identity-and-sessions.md](../docs/identity-and-sessions.md).

## kratos_capture_state

A key/value table in the Kratos database, not in `db/schema.sql` and not counted. It holds the installation
state of the capture triggers (`installed_at`, `shape`), which must be durable in the provider database even
when core is down.

## identity_binding

A provider identity outlives the actor's live specialization: parking the actor keeps the binding. A column on
`user` cannot keep deleted bindings, and an attribute cannot enforce uniqueness of `(provider, external_id)`,
which is the primary key. `actor_id` is a foreign key to `entity`. The row has a lifecycle (`bound`,
`unconfirmed`, `deleted`) and carries `sessions_not_before`, the cutoff before which sessions are refused.
`capture_cursor` is the last Kratos capture notice whose second-factor changes were reported, so each change is
told once (#429).

## Entitlement creation admission

No table. `account_entitlements` returns usage and grants per entitlement, `space_creation_plans` returns the
plan candidates and `assign_space_base_plans` applies the selected plan in the creation transaction. The
creation-options read and the create-space admission use the same functions. See
[docs/actors-and-membership.md](../docs/actors-and-membership.md).

## Membership request chains and admission

`membership_request.parent_request_id` is a self-referencing foreign key with `ON DELETE RESTRICT` and a
no-self CHECK, not an attribute: invitation resolution walks the chain. `authz_credential_role_selection`
selects the `credential_allowed_role` row that applies to a role and actor type on a resource, falling back to
the type default. Application answers are validated against the `core/membership_answers` schema. No table.

### Declared space placement and creation overlays

A space is placed by `entity_type_allowed_hierarchy` rows, which say where each type may sit.
Creation gates are the typed `entity_type_config.creation_rules` array. The platform's tutorial set is the
`tutorials` row of `template_slot`.

### Request acting identity

`actor_acts_for(requester, subject)` answers whether one actor may act for another. No table or column.

### Scoped delegation relationship

`delegation_grant_for(requester, effective)` looks up an explicit delegation grant between two actors. The
grant is a `core/delegation_grant` actor attribute; revoking removes the row. `authz_subject_of` builds the
subject for a requester and effective actor. No table.

## DocRole

GraphQL enum, no storage. The role a document plays for its owner.

## DocType

GraphQL enum, no storage. The document's editor or file type.

## Document

GraphQL type. A document is an existing entity (`document`); the type adds no table.

## DocumentCan

GraphQL type, no storage. The document's privilege verdicts.

## UpdatePolicy

GraphQL enum, no storage. Reports the document's stored update policy.

## Post

GraphQL type. A post is an existing entity (`post`); the type adds no table.

## PostCan

GraphQL type, no storage. The post's privilege verdicts.

## PostOrder

GraphQL enum, no storage. The orderings of a post list.

## PostStatus

GraphQL enum, no storage. Reports the stored post lifecycle state.

## MemberConnection

Relay connection for `Member`, generated by `cmd/tools/gen-connections`. Pagination transport, not an entity.

## MemberEdge

Relay edge for `Member`, generated by `cmd/tools/gen-connections`. Pagination transport, not an entity.

## MembershipRequestConnection

Relay connection for `MembershipRequest`, generated by `cmd/tools/gen-connections`. Pagination transport, not
an entity.

## MembershipRequestEdge

Relay edge for `MembershipRequest`, generated by `cmd/tools/gen-connections`. Pagination transport, not an
entity.

## PostConnection

Relay connection for `Post`, generated by `cmd/tools/gen-connections`. Pagination transport, not an entity.

## PostEdge

Relay edge for `Post`, generated by `cmd/tools/gen-connections`. Pagination transport, not an entity.

## GenericActor

GraphQL type, no storage. Represents an actor of any declared actor type that has no specialized type.

## ActorCan

GraphQL type, no storage. The actor's privilege verdicts as action flags.

## Entry-role admission, liveness and removal

`credential_allowed_role.requires_entry_role` names the role a holder must also hold on the same resource, and
`entity_type_config.membership_entry_role` names a resource type's entry role.
`entity_type_config.revoke_dependents_roles` lists the roles whose removal also removes the holder's dependent
credentials. `assign_creator_roles` gives a new resource's creator its roles. These are columns and one
function; no table.

## graphql_matrix_configuration
Not a table. `ConfigMatrix` exposes the homeserver URL and server name on the public configuration.
`MatrixAccess` exposes the signed-in viewer's Matrix user id, session base URL and expiry. No storage is added.

## Provisioning identity transition

No table. Core creates or links the actor, binds its provider identity in `identity_binding` and records the
audit entry in one transaction. `TestIdentityProvisionWithoutActorScope` and `TestCoreRegistersProviderSignup`
cover it.

## Bound viewer SQL entry

No table. `bound_requester()` validates the transaction-local requester and effective-actor settings and
raises AKZ01 when they are missing or malformed. `bound_actor()` returns the effective actor. A viewer's
identity is transaction context, not an argument supplied by the caller. A missing context never means
anonymous: anonymous viewers bind the anonymous actor.

`scripts/check-sql-actors.py` (`make check-sql-actors`) counts every SQL call that passes an explicit actor to
an authorization function instead of `bound_actor()` or `bound_requester()`. Each allowed call is a row of
`probes` in `scripts/sql-actor-probes.json`, and the row's `proof` text must appear in this file. The
inventory is empty.

| Call site and actor expression | Calls | Owner | Reason |
| --- | ---: | --- | --- |

## Audit personal-data scrub

No table. An audit category declares the payload keys that hold personal data (`pii_keys`). Scrubbing an actor
removes those values from its audit payloads in the same transaction as the scrub.
`TestActorLifecycleKeptUserSignsUpAgain` covers the keep path over GraphQL, the refused restore and the scrub
path in the service.

## message

One relation holds every message record of a room: content events and participation. Contact messages use it
too, scoped to the recipient actor. Read markers and receipts are `read_marker` rows; account data is
actor-state attributes.
Attributes store one value per key and cannot hold repeated, independently addressable events or foreign keys
between them. A JSON array per room would rewrite the room on every write and could not be paginated,
deduplicated or written concurrently. `outbox` and `activity` are effects with other retention; neither is the
chat history. A message is not an entity and has no grant policy of its own.

Typed columns are the indexed identity, order and relation dimensions: `id`, `scope_id` (the room), kind,
sender, `state_key`, relation and reply-root references, the dedupe key and request hash, the client's
`transaction_id` (#402), `origin_server_ts` and the writing transaction `tx`. Bodies stay in a
schema-validated `payload`. Order inside a room is `origin_server_ts`, unique per room. See
[docs/messaging-and-matrix.md](../docs/messaging-and-matrix.md).

## read_marker

A Matrix read marker or receipt is the reader's current position in a room: one value per room, reader, kind
(`receipt`, `private_receipt`, `fully_read`) and category (unthreaded, main or a thread root), moved forward in
place. As `message` rows every move added a row, so each read had to find the current one among a room's history
(#404). It is filtered and joined by room, reader and kind, compared by its target's `origin_server_ts` in unread
counts, and read by a sync position through its own `tx`: typed columns, keyed by those four. An attribute holds one
value per entity, actor, type and key, has no room-scoped `tx` for a sync position and no target time to compare.
It is not an entity: it follows its room's READ and needs no grant of its own, and it has no lifecycle.

## Native projection declarations

No table. Every room kind is served from the `room` row. A post's `comments_enabled` fact is an `entity_fact`
row and `comments_on_responses` is a key of `post.response_policy`. Matrix user, room and event ids are rendered
from the entity and message UUIDs, so no id mapping is stored. See
[docs/messaging-and-matrix.md](../docs/messaging-and-matrix.md).

### Native capture: existing outbox rows

No table or column. Facts for other consumers are `outbox` rows.

### Actor-face invalidation follows participation provenance

No table or column. An actor's face is its `profile` row: display name and `avatar_file_id`.

### Capture audience classification

There is no audience entity type and no audience credential. Audiences are declared per actor type in
`entity_type_config.authz_audiences`. The anonymous visitor is an actor of entity type `anonymous`.

## parked_actor

Parking keeps an actor's entity identity and removes its live specialization. An attribute cannot replace the
specialization or enforce one parking record per actor, its source-type foreign key and its executor foreign
key. One table serves user, organization, guest, account and virtual contributor. `mode` is `scrub` or `kept`; kept scalar data is a JSON
document in `retained`. `verified_by` stays an indexed entity foreign key and is allowed only for
organizations. Guests are kept only. See
[docs/actors-and-membership.md](../docs/actors-and-membership.md).

`audit_entry.recorded_tx` is a NOT NULL `xid8` defaulting to `pg_current_xact_id()`. It records the inserting
transaction, which an audit id alone does not prove.

### Native avatar locators

A Matrix avatar URL resolves through a link of role `mxc_avatar` to the owner's current
`profile.avatar_file_id`. `matrix_media_access` decides the read for the bound caller.
`link_role_user_visible` reads a link role's declared visibility and `face_is_fixed` is the one predicate for
a fixed face. No table.

### Bound audit attribution and writer inventory

No table. Audit rows carry the requester and the effective actor. The Go writers pass both explicitly; no
trigger fills them. `TestAuditAttributionRoundTripsBothInsertPaths` covers the shared writer.

## Privacy-revocation audit payload policy

No table. An audit category declares its name and read rule. The actions, outcomes and payload shapes of
`platform_operations` entries are fixed in the code that writes them.

### Spine-only tombstone transition

Deleting a document uses the existing entity row, not another table. The entity becomes type `tombstone` and
keeps its id, parent, creator and creation time; the `document` row and the content rows go. The draft sweep
(`DraftSweepService`) runs the same transition for drafts past `document.draft_expires_at`.
`TestDeleteDocumentLeavesATombstoneAndPurgesItsContent` and `TestDraftSweepRemovesOnlyDraftsPastTheirGrace`
cover it.

## Activity event-time contract freeze

Five SQL functions, no tables or columns: `outbox_fact_observation` and `outbox_event_facts` observe the
declared event-time facts when an outbox row is enqueued, `activity_producer_routes` selects the sources,
`activity_selected` compares the stamped JSON and `activity_projection` extracts the declared paths and
derives the activity id. A missing required fact aborts the writing transaction with AKV04. See
[docs/events-notifications-search.md](../docs/events-notifications-search.md).

### Shared space activity policy validation

`space_activity_policy(options)` returns the validated activity policy of the platform options or fails. No
table or column.

### Agent creation graph

`create_agent_graph` creates a hosted virtual contributor: the actor with its profile, its `ai_persona` and
its knowledge selection. It reuses `create_entity_with_profile`. `agent.knowledge_kind` is `space`,
`external`, `none` or `other`, and the CHECK `agent_knowledge_pair` requires `knowledge_entity_id` exactly for
`space`. No table is added beyond `ai_persona`.

### Curated homepage presentation

An innovation hub's curated items are `entity_reference` rows of role `item`, ordered by `sort_order`. The hub
type declares the role in its options. Being referenced grants nothing: each target is still checked for READ.
No column, table or grant.

### Declared pending invitation credential for virtual contributors

`entity_type_config.membership_invitee_role` names the pending credential that an invitation mints on a
resource type. NULL means an invitation mints none. No table.

### Creation projection from the statement's existing grants

No table. The account licensing query returns one row per creation option with its availability and remaining
capacity. `TestAccountLicensingGrantSet` covers it.

### Public actor SDL and request publicness

GraphQL types only: `AgentKind`, `Attestation`, `OrganizationMembership` and `SpaceMembership`
(`internal/adapter/graphql/schema/actors.graphql`). No table.

## AgentModelCard

GraphQL type, no storage. Projects the model-card declarations of an agent.

## AgentModelCardSpaceUsage

GraphQL type, no storage. One usage group of a model card.

## AgentModelCardFlag

GraphQL type, no storage. One descriptive name and enabled flag inside a usage group. It is never a permission.

## AgentModelCardMonitoring

GraphQL type, no storage. The optional monitoring statement of a model card.

## Space-card audience metadata

`entity_type_config.read_meta_fields` is a typed array of the fields readable with READ_META. No table.

## Optional public links and homepage status selection

No table or column. The `core/innovation_hub_settings` setting holds the hub's selection type (`list` or
`visibility`) and an optional `status_filter`. In list mode the items are the `entity_reference` rows of role
`item`.

## room_agent

One agent binding per whole room: `room_id` is the primary key and a foreign key to `room`. The agent and the
optional engine continuation token (`external_ref`) are facts of that binding. `reset_at` records when the
conversation context was last reset.

## room_agent_reply

A binding per room and reply-root message; several reply chains in one room may bind different agents.
`room_agent` targets whole rooms. A reply root is a message, not an entity, so `entity_reference` cannot carry
it.

The primary key is `(room_id, reply_root_id)`, with foreign keys to `room` and `agent` and a composite foreign
key to `message(scope_id, id)`. The composite key proves that the root message belongs to the room. A second
binding for the same root, a missing endpoint or a root from another room is refused by the keys.

## agent_config_secret_path

A mapping per agent kind from an input pointer to the stored secret-reference pointer, keyed by
`(kind, input_path)`. It is operational registry data. A choice, label, link or setting cannot enforce the
compound key and keep the two pointers distinct.

## ai_persona

An AI persona (engine, configuration document and the time its knowledge was last ingested) exists with or
without a virtual contributor. The `agent` row points to its persona through `agent.ai_persona_id` and cannot
hold a persona that no actor carries. A setting would turn several personas into one JSON list without
identity. As entities of type `ai_persona`, personas get an id, attribution, their own `secret` rows and rules
on their type.

## platform_actor_seed

Named import identities, each with its target actor type and original type as foreign keys to
`entity_type_config`. They are import declarations, not entities. A choice, link or attribute cannot hold two
typed type references, and a type-config column cannot hold a variable number of keyed rows.

## entity_marker

A unique well-known name that points to one entity by foreign key, for example the guidance assistant. An
`entity_reference` row cannot enforce uniqueness by name, because its key includes the owner and the target. A
scalar attribute would store the id as JSON.

## entity_list_order

The default list order per entity type: column and direction. It is query configuration joined by the typed
entity type. Choices, labels and references cannot express the key without JSON.

## delete_blocker_kind

The vocabulary of reasons a delete preflight can report, each with its meaning and the entity types it applies
to. A choice value cannot hold the typed entity-type set and an attribute would store the declaration in JSON.

## retention_policy

One row per retention family: the relation, its clock column and the terminal action (`delete` or `expire`).
It is worker configuration with no entity id and no authorization scope. A setting or attribute would put the
dispatch in JSON.

## reserved_handle

One row per reservation scope and word, which is the primary key. `handle_allowed` reads this table. A
type-level array would lose the per-word key. `exempt_entity_types` lists the entity types a reservation does
not bind.

### API key revocation and scopes

Revocation is the nullable foreign key `api_key.revoked_by`; an unrevoked key has no revoker. There is no side
table. Scopes are the `api_key.scopes` array. `key_hash` is the SHA-256 of the key, exactly 32 bytes.

## secret

An entity-owned encrypted secret: `owner_entity_id`, `kind`, `ciphertext` and rotation time. The ciphertext is
one key-version byte, a 12-byte nonce and the AES-256-GCM ciphertext with tag. The additional data is the
secret row's UUID, which binds the value to its row. The key never reaches PostgreSQL. `internal/secretbox` is
the one codec. `ENCRYPTION_KEY` supplies one base64-encoded 32-byte key, recorded as version 1 in the envelope.

### Organization settings

Organization settings are properties of the `core/org_settings` setting. No table or column.

## Existing type and parent own the handle

No table. A handle is unique per `(entity_type, parent_id, handle)` through a partial unique index on
`entity`. Virtual contributor, innovation pack and innovation hub handles are also unique platform-wide per
type through their own indexes. Every entity has a parent, so every handle is scoped by a real parent. A CHECK
on `entity.handle` owns the grammar, and the handle guard trigger applies `reserved_handle`.

`entity.updated_at` is on the entity row for every type. One column serves all types and can be sorted on.
Writers set it explicitly in their statements; no trigger does.

## innovation_pack

An entity type with its own specialization row, not a space kind. `entity` and `profile` hold identity and
presentation. The pack's parent is its hosting account, so hosting needs no account column and a transfer is a
move. The row holds `listed` and `discovery_scope`.

## innovation_hub

An entity type with its own specialization row, parented on its hosting account like a pack. The row holds the
unique `subdomain`, `listed` and `discovery_scope`. Curated items are `entity_reference` rows. A hub is not a
space and not the parent of the items it lists.

## access_tokens

The access-token table of the WOPI service (`cmd/file/wopi-service`): token, `file_id` (foreign key to `file`), `actor_id` (foreign key to
`entity`), permissions and expiry. No other row or column carries a WOPI token.

## gallery_item

An owner holds an ordered set of gallery items. Each item has its own file foreign key, sort order, alt text,
display name, aspect ratio and creator. Clients list the items by owner and order. The owning entity decides
access.

## About foundation declarations

No table or column. The About fields of a space or actor reuse `profile`, `entity_attribute`, choice rows and
the per-type options.

## Canonical membership and storage values

GraphQL types only. `WithheldRole` reports a role that was requested but not granted, stored in
`membership_request.withheld_roles`. `JoiningSpace` carries the display name and link of a space the addressee
would join. `StorageCan` is the upload verdict on `StorageSummary`.

## columns — served-domain declarations

`entity_type_config.authz_served_kinds`, `authz_served_privileges` and `authz_served_condition` declare which
kinds and privileges of a type the rules serve. They tell "not modelled" from "denied", which the absence of a
grant cannot express. They are typed columns on the existing type row.

## columns — typed private-read declarations

`entity_type_config.read_projection` declares what a read of the type returns. `read_can_rules` holds the
typed privilege questions behind the `can` flags; they are questions, never grants.
`attribute_type.read_privilege` is the privilege that guards reading an attribute. Typed columns keep JSON
parsing out of the read path.

## columns — evaluator carriers

The evaluator does not name entity types, tables or columns, yet it must read an entity's kind and an actor's
status. Each value is one per type, so it lives on the existing registry row.

`entity_type_config.authz_kind_column` names the column of the type's specialization table that holds its
kind; NULL for a type with no kind.

`entity_type_config.authz_status_column` names the column that holds an actor type's lifecycle status; NULL
for every other type.

`entity_type_config.authz_public_annotation` is the privilege that `authz_public_read` asks for the public
actor. A CHECK allows it only on actor types and a unique partial index allows one such row.
`attribute_type.authz_masks_acting` marks the actor attribute whose rows mask acting-for; a CHECK admits it
only on `actor_only` types.

## columns — typed credential
`credential.actor_type` and `credential.resource_type` are the entity types of the holder and of the resource.
Composite keys keep them equal to `entity`, and `ON UPDATE CASCADE` follows an in-place type change (tombstone,
parking). The evaluator reads a credential by type without a join to `entity`, through the indexes
`credential_holders_typed` and `credential_held_typed`. The trigger `trg_credential_fill_types` fills both
columns, so no writer names a type.
