# Data model

The server stores its domain in one PostgreSQL schema, defined in `db/schema.sql`. Every domain object that
can be addressed, parented or authorized is a row of one table, `entity`. That row carries the object's type,
its parent and its URL handle. Type-specific columns live in a second table that shares the primary key, and
everything a feature adds on top (settings, sections, choice lists, per-actor state, relations) is stored as
rows of a small set of generic tables.

## The entity tree

```sql
CREATE TABLE entity (
  id            uuid PRIMARY KEY DEFAULT uuidv7(),
  entity_type   public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  parent_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  handle        text,
  authoring_scope_id uuid,
  created_by    uuid NOT NULL REFERENCES entity(id),
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT entity_platform_self_parent CHECK ((parent_id = id) = (entity_type = 'platform')),
  UNIQUE (id, entity_type),
  ...
);
```

The tree is `entity.parent_id` and nothing else. The column is `NOT NULL`, so an entity without a parent
cannot exist. `UNIQUE (id, entity_type)` is the target of the composite foreign keys described below.

`authoring_scope_id` is a cache of position kept by the trigger `authoring_00_position`: the template's id for a
template and everything in its body, `NULL` for live content. A client write of it is refused, and so is a move
across the boundary between template and live content; such a transition is a copy. The template rules built on
it are in [Spaces and their content](spaces-and-content.md#storage).

### The platform is its own parent

The root of the tree is the single `platform` entity. Its `parent_id` equals its own `id`. Two constraints fix
this:

- the check `entity_platform_self_parent` allows `parent_id = id` for the type `platform` and for no other
  type, and requires it for `platform`;
- the unique index `uq_entity_platform` (on rows where `parent_id = id`) allows one such row.

The SQL function `platform_id()` returns that row's id (`SELECT id FROM entity WHERE parent_id = id`). Every
other entity has a real, different parent.

### How tree walks terminate

Because the root points at itself, an upward walk never meets a `NULL`. Every walk therefore stops explicitly
where `parent_id = id`:

- `entity_ancestors(id)` returns the entity and its ancestors with a depth; its recursive step joins the
  parent only while `up.parent_id <> up.id`.
- `entity_subtree(id)` returns the entity and its descendants; its recursive step selects children with `id <> parent_id`, so the platform is not returned as its own child.
- The depth counters inside the structural triggers, and the recursive queries under
  `internal/adapter/postgres/queries/`, carry the same condition.

`internal/adapter/postgres/entity_walk_test.go` runs the repository's ancestor walk and `entity_ancestors`
from the platform and from a deep entity and asserts that both end at the platform.

### Which parent a type may have

`entity_type_allowed_hierarchy(parent_type, child_type, max_depth)` lists the allowed parent-to-child edges.
The trigger `entity_validate` on `entity` rejects an insert or a move whose edge is not listed, and enforces
`max_depth`, which bounds how many consecutive ancestors of the same type a child may have. The seeded rows
are in `db/seed/types/entity_type_allowed_hierarchy.tsv`:

| Child type | Allowed parent types |
|---|---|
| `space` | `platform`, `space` (`max_depth` 2), `template`, `tombstones` |
| `post` | `space`, `post` (`max_depth` 1), `knowledge_base`, `forum_category`, `template` |
| `document` | `space`, `post`, `room`, `account`, `user`, `organization`, `virtual_contributor`, `knowledge_base`, `innovation_pack`, `platform`, `template` |
| `room` | `space`, `post`, `document`, `messaging` |
| `template` | `platform`, `space`, `innovation_pack` |
| `user`, `organization`, `guest`, `anonymous`, `service_actor` | `platform` |
| `parked_actor` | `platform`, `user`, `organization`, `account` (a parked account or virtual contributor stays under its owner) |
| `account` | `user`, `organization` |
| `virtual_contributor`, `innovation_pack`, `innovation_hub` | `account` |
| `knowledge_base` | `virtual_contributor` |
| `membership_request` | `platform`, `space`, `organization`, `document` |
| `forum` | `platform` |
| `forum_category` | `forum` |
| `messaging`, `ai_server`, `licensing` | `platform` |
| `ai_persona` | `ai_server` |
| `tombstones` | `platform` |
| `tombstone` | `platform`, `template`, `space`, `account`, `post`, `user`, `organization`, `virtual_contributor`, `document`, `knowledge_base`, `innovation_pack`, `forum_category`, `messaging`, `room`, `parked_actor` |

A few consequences of these rows:

- A root space, also called a top-level space, is a child of the platform. Who hosts it is the column `space.account_id`, not its parent. The
  deferred constraint trigger `space_hosting` requires `account_id` on a root space and forbids it on a nested
  one and on a space in a template's body.
- An account is a child of the user or organization that owns it (one account per owner, by the unique index
  `uq_one_account_per_owner`). Innovation packs, innovation hubs and virtual contributors are children of
  their hosting account, so they need no account column.
- A membership request is a child of the entity it asks to join.
- There is one forum (the unique index `uq_entity_forum`).
- Moving an entity is an update of `parent_id`. `entity_validate` checks the new edge at once; the deferred
  constraint trigger `entity_reparent` re-checks the moved subtree at commit: root-space hosting, post nesting
  depth, and that each role holder in the subtree still meets its parent-role requirement.
- Deleting an entity deletes its subtree (`parent_id` is `ON DELETE CASCADE`).

### Handles

`entity.handle` is the optional URL segment: 1 to 64 characters matching `^[a-z0-9](-?[a-z0-9])*$` (the check
`entity_handle_grammar`). It is unique per `(entity_type, parent_id)` (`uq_entity_handle`); virtual contributor
handles are also unique platform-wide (`uq_entity_vc_handle`), and pack and hub handles platform-wide per type
(`uq_entity_pack_hub_handle`). A membership request has no handle.

Whether a type has a handle is its `entity_type_config.options.handle`: `minted` or `none`, and for documents
`options.handle_by_kind` per kind. The table `reserved_handle` lists names that may not be used, and the trigger
`entity_handle_guard` rejects an invalid or reserved handle through `handle_allowed`. When no handle is given for
a minted type, the entity factory calls `mint_handle`, which derives candidates from the display name, adds a
numeric suffix, reads each window of candidates as one set and returns the first free one. If a concurrent
creation commits the same handle first, the factory mints again instead of failing; a handle the caller supplied
that is taken still fails (migration `0054`, #429).

## Entity types

An entity type is a value of the PostgreSQL enum `public.authz_entity_type` and a row of `entity_type_config`.
The configuration row holds what generic code needs to know about the type: whether it is an actor, whether it
needs a profile, which table specializes it, which column holds its kind, and typed declarations read by the
authorization evaluator and the read layer, plus a JSON `options` document of type-level defaults.

The seeded types (`db/seed/types/entity_type_config.tsv`):

| Type | Actor | Profile required | Specialization table | Kind column |
|---|---|---|---|---|
| `platform` | no | yes | none | none |
| `user` | yes | yes | `user` | none |
| `organization` | yes | yes | `organization` | none |
| `virtual_contributor` | yes | yes | `agent` | `kind` |
| `service_actor` | yes | yes | `agent` | `kind` |
| `guest` | yes | yes | `guest` | none |
| `parked_actor` | yes | no | `parked_actor` | none |
| `anonymous` | yes | yes | none | none |
| `account` | yes | yes | `account` | none |
| `space` | yes | yes | `space` | none |
| `knowledge_base` | no | yes | none | none |
| `post` | no | yes | `post` | `content_kind` |
| `document` | no | yes | `document` | `doc_type` |
| `room` | no | no | `room` | `kind` |
| `template` | no | yes | `template` | `kind` |
| `membership_request` | no | no | `membership_request` | `kind` |
| `innovation_pack` | no | yes | `innovation_pack` | none |
| `innovation_hub` | no | yes | `innovation_hub` | none |
| `forum` | no | yes | none | none |
| `forum_category` | no | yes | none | none |
| `ai_persona` | no | no | `ai_persona` | none |
| `messaging` | no | no | none | none |
| `ai_server` | no | no | none | none |
| `licensing` | no | no | none | none |
| `tombstone` | no | no | none | none |
| `tombstones` | no | no | none | none |

A type with no specialization table exists as `entity` rows only.

An entity can change type in place: an actor that is parked becomes a `parked_actor`, and a removed entity can
become a `tombstone`. The id stays the same. A space removed with `deleteSpace` is the exception: it keeps its `space`
type and moves under the `tombstones` umbrella (see below). A space in a template's body still becomes a `tombstone`
when the template is retired. On such a change the trigger `entity_validate` removes the
entity's `entity_fact` rows, and the composite foreign keys of `credential` and `profile` follow the new type
through `ON UPDATE CASCADE`.

### The tombstones umbrella

`tombstones` is a seeded entity (`db/seed/platform/entity.tsv`) that is a child of the platform and has no handle.
Deleting a space re-parents it, with its whole subtree, under this node. The subtree keeps its types, ids, content
and files, and the former parent and account are recorded in the audit entry, which is what moving the space back
needs. No grant, inheritance or implication row names the umbrella, and the grant rules that reach a node through
the `platform_child` path (see [Authorization](authorization.md#paths)) do not apply under it, so nobody holds a
privilege on anything below it. The one exception for now is a file's own uploader, who keeps reading what they
uploaded.

## Kinds

A kind subdivides a type. All kinds are values of one enum, `public.authz_entity_kind`; the column that stores
an entity's kind is named in `entity_type_config.authz_kind_column`, and it lives in the specialization table.
`agent.kind` uses the domain `public.authz_agent_kind`, which limits that enum to the four agent kinds. A new
kind is a new enum label: it goes into one migration and its first use into the next, because PostgreSQL must
commit the label before it can be used.

| Type | Column | Kinds |
|---|---|---|
| `virtual_contributor`, `service_actor` | `agent.kind` | `vc`, `assistant`, `service`, `bot` |
| `post` | `post.content_kind` | rows of `post_kind` (below) |
| `document` | `document.doc_type` | `excalidraw`, `richtext`, `office_text`, `office_sheet`, `office_slides`, `office_drawing`, `pdf` |
| `room` | `room.kind` | `comments`, `updates`, `direct`, `group` |
| `template` | `template.kind` | rows of `template_kind`: `space`, `post`, `document`, `guidelines`, `response_default`, `classification` |
| `membership_request` | `membership_request.kind` | `membership_application`, `membership_invitation`, `platform_invitation`, `membership_offer` |

A space has no kind. Things that resemble a space but behave differently (innovation packs, innovation hubs,
knowledge bases, the forum) are entity types of their own.

Post kinds are rows of the table `post_kind` (`db/seed/types/post_kind.tsv`). Each row states whether the kind
may be the content of a post (`text`, `document`, `cta`, `gallery`, `poll`, `event`, `form`, `task_board`,
`contributors`, `spaces`), the kind of its responses (`text`, `document`, `link`, `task`, `form_response`),
which table holds its content, and whether it can be a template, has a room, is edited live, or is computed
at read time (`contributors`, `spaces`). A post's
responses are child posts: `post` may parent `post` one level deep.

`post.allowed_response_types` stores the ordered ordinary contribution choices. The choices use the
wire values `post`, `whiteboard`, `link`, `memo`, `collabora_document` and `task`. The stored
response policy retains a narrower Office subtype list or an explicit noncanonical full Office order.
Reads and template export reconstruct the legacy document subtype list from these two values.
The board keeps `content_kind = 'task_board'`
and stores its introduction in the `board_framing` fact. The CONTENT document and RESPONSE_DEFAULT
document occupy separate slots. Private form submissions are child posts of kind `form_response`
and use the form's response policy. They sit outside the ordinary admission list and the board's columns.
The ordered-list upgrade preserves board admission, card kinds, and placement from the schema it upgrades.
Boards and cards already converted to tasks by the earlier board repair retain those kinds.

## Specialization tables

A specialization table holds the columns of one type (or, for `agent`, two types). Its shape is always the
same:

- `id uuid PRIMARY KEY` equals the id of the `entity` row.
- An `entity_type` column, constrained by a check to the table's type or types.
- `FOREIGN KEY (id, entity_type) REFERENCES entity(id, entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY
  DEFERRED`. The pair key guarantees that a specialization row is attached to a spine row of the right type;
  the deferral lets one transaction insert both rows in either order.

Deleting the `entity` row removes the specialization row through the cascade. The reverse holds for `user`,
`organization`, `agent`, `account`, `guest`, `parked_actor`, `space`, `post`, `document` and `template`: each
has a `<table>_spine_delete` trigger that deletes the `entity` row when the specialization row is deleted,
unless the entity has meanwhile changed type.

The SQL function `create_entity_with_profile` creates a complete entity in one call: the spine row (minting a
handle), its default facts, a profile when the type requires one or profile values are given, a storage bucket
when the type declares a default bucket, and the specialization row from the given column values. The type
factories `create_user_graph`, `create_organization`, `create_space_graph`, `create_guest_graph`,
`create_agent_graph` and `create_membership_request` build on it. No query or Go string inserts into `entity`
directly: `make check-entity-inserts` (`scripts/check-entity-inserts.py`) fails such a write, and an
`organization` row written outside `create_organization`.

## References beyond the tree

A relation between two entities that is not parent and child is never a second tree. It takes one of two
forms.

**A foreign-key column**, when the relation is a fixed property of the type:

| Column | Meaning |
|---|---|
| `space.account_id` | the account hosting a root space |
| `agent.knowledge_entity_id` | the knowledge source of a virtual contributor |
| `agent.ai_persona_id` | the AI persona an agent uses |
| `organization.verified_by` | the actor who verified the organization |
| `space.origin_template_id` | the template a space was created from |
| `post.stage_id`, `space.current_stage_id` | a `choice` row used as stage |
| `document.content_file_id`, `document.preview_file_id` | the stored snapshot and preview files |
| `membership_request.actor_id`, `membership_request.decided_by` | the actor a request concerns, and the actor who decided it |
| `entity.created_by` | the creating actor |

**An `entity_reference` row**, for every other relation. The table holds `owner_entity_id`,
`target_entity_id`, `role`, `sort_order` and `created_at`, with the primary key `(owner_entity_id, role,
target_entity_id)`; both ids cascade on delete.

A role is valid only if it is declared: the generated `role_namespace` column and the foreign key require an
`attribute_type` row with namespace `entity_reference.role` and the role as its name. That row says which owner types may carry the role
and, in its options, which target types are allowed, the cardinality, and which privilege a client needs to
write it. The declared roles are:

| Role | Owner types | Use |
|---|---|---|
| `item` | `innovation_hub`, `post` | an ordered, curated list of entities |
| `trusted_org` | `space` | organizations a space trusts |
| `host` | `space` | the hosting account, a copy of `space.account_id` |
| `addressee` | `membership_request` | the actor a request is addressed to |

`host` and `addressee` are declared with write privilege `internal`: no client request sets them. The `host`
row is written by the code that sets or changes a space's account, in the same transaction as
`space.account_id` (space creation in `db/schema.sql`, moves in `internal/app/space_move.go`).
`internal/app/references.go` admits client writes of the other roles against the role's declaration.

## Profiles

The table `profile` holds the presentation of an entity: `display_name` (1 to 128 characters after trimming),
`tagline`, `description` (Markdown), `location` (JSON), and four image slots with alt texts: `avatar_file_id`,
`banner_file_id`, `banner_wide_file_id`, `card_file_id`. Its primary key is the entity id, so an entity has at
most one profile and there is no profile entity between an owner and its fields. It also carries the entity's
`entity_type`, held equal to the entity's by the foreign key `(entity_id, entity_type)` with `ON UPDATE CASCADE`,
so that a room's profile may leave `display_name` NULL while every other type's profile must have one (the check
`ck_profile_display_name_required`; migration `0013`, #253). How rooms are named is in
[Rooms, messaging and the Matrix client API](messaging-and-matrix.md#room-name-topic-and-avatar).

`entity_type_config.requires_profile` states whether an entity of the type is created with a profile. For the
other types a profile is optional and is created only when a name, tagline or description is supplied. A room
is such a type. A room under a content entity keeps a copy of its owner's display name in its own profile,
written when the owner is renamed (`RenameContentRooms` in
`internal/adapter/postgres/queries/space_write.sql`), so reading a room's name needs no walk to its owner.

## Fixed root rows and umbrella nodes

The initial migration inserts a fixed set of entities with well-known ids (`db/seed/platform/entity.tsv`):

| Id (last digits) | Type | Role |
|---|---|---|
| `…0001` | `platform` | root of the tree, its own parent |
| `…0002` | `messaging` | umbrella node |
| `…0003` | `ai_server` | umbrella node |
| `…0004` | `licensing` | umbrella node |
| `…0005` | `forum` | the single forum; its eight categories are `…0030` to `…0037`. The forum's list leaves out a category whose own `archived` fact is true |
| `…0006` | `tombstones` | umbrella node for deleted spaces (see [above](#the-tombstones-umbrella)) |
| `…0008` | `anonymous` | the one actor that stands for a visitor who is not signed in |
| `…000b` | `service_actor` (handle `core`) | the system actor recorded as creator of system-created rows |

`messaging`, `ai_server` and `licensing` are umbrella nodes: ordinary entity types with no specialization
table and one seeded instance each, directly under the platform. An umbrella node does two things.

- It is the parent of the items of one platform function. Direct and group rooms are children of `messaging`;
  AI personas are children of `ai_server`. There is no separate conversation entity: a direct or group
  conversation is a room.
- It is the authorization target of that function. The grant rules in `db/seed/rules/grant_rule.tsv` that
  concern messaging, the AI server and licence plan management name these types as their target, while
  platform-level grants name the platform. Licence plans themselves are catalogue rows (`license_plan`,
  `plan_entitlement`, `plan_assignment`), not entities.

An umbrella node is not a wrapper. The model has no per-owner wrapper object between an owner and its parts: a
space's posts, rooms, templates and profile attach to the space itself.

## Extension by data

Adding a feature should add rows, not tables or schema code. The schema provides generic carriers, and a
feature declares what it stores in them.

| Need | Declaration | Stored in |
|---|---|---|
| A JSON section or settings document on an entity | `attribute_type` row of kind `section` or `setting` | `entity_attribute` |
| State per actor and entity (reactions, votes) | `attribute_type` row of kind `actor_state` | `entity_actor_attribute` |
| A list of options, and which entities carry which option (stages, polls, classifications, task columns) | `attribute_type` row of kind `choice_set` | `choice_set`, `choice`, `label` |
| A typed value that authorization rules read | `fact_type` row per (fact, entity type) | `entity_fact` |
| A relation between entities | `entity_reference.role` row | `entity_reference` |
| A kind of link on an entity | `attribute_type` row of kind `link_role` | `link` |
| An event or notification payload shape | `attribute_type` row of kind `outbox`, `notification` or `message` | `outbox`, `notification`, `message` |
| A signed statement about an entity (organization verification, document signature, model card) | `attribute_type` row of kind `attestation` | `attestation` |
| A new post kind or template kind | an `authz_entity_kind` label and a `post_kind` or `template_kind` row | `post`, `template` |
| A type-level default or limit | `entity_type_config` column or `options` key | read at startup or by SQL |

`attribute_type` is the registry: one row per declared name, unique by `(namespace, name)`, with a `kind`, the
entity types it applies to, an optional JSON Schema (`value_schema`) and options. Triggers on
`entity_attribute` and `entity_actor_attribute` check a stored value against its declaration.

### Declarations as rows, behaviour in code

A value is declared in the database only when changing the row changes behaviour without a code change: a
parameter that generic code reads, or a selector among behaviours that code implements once and several rows
share. Behaviour itself is Go. The reason is that a row cannot create code; a value that only repeats what one
piece of code already does would have to be kept in step with it by hand.

Kind-specific behaviour lives in the package `internal/kind` and nowhere else:

- `PostHandler` is the fixed lifecycle of a post kind: `Validate`, `BeforeCreate`, `SideEffects`, `Export`,
  `Upgrade`, `Resolve`. Each handler registers itself under its kind name in an `init` function, for example
  `RegisterPost("poll", pollHandler{})`. A kind without a registered handler gets `Default`.
- `AttributeHandler` (`Validate`, `Derive`, `Project`) covers attribute types that need more than the generic
  behaviour. A registry row selects one by name in `attribute_type.options.handler`.
- The same package holds the message, notification and membership handlers.

`internal/kind/registry.gen.go` lists the seeded post kinds, attribute types and entity types. It is generated
from `db/seed` by `cmd/tools/gen-registry` (`make gen-registry`). At startup Core, File and Collaboration load the
registry through `internal/adapter/postgres/registry_loader.go`, which calls `kind.Verify`; a row that names a
handler the binary does not contain stops the process. Core's load also fails when an outbox declaration binds a
Core capability to a consumer handler that the binary does not register.

### Adding a table

A new table needs a written argument that the need is not met by one of the carriers above. `db/proofs.md`
holds one `## <table>` section per table added beyond the baseline. Its test: a value that is sorted,
filtered, joined or aggregated is a column or typed row; one that needs foreign-key integrity, a navigable id
or its own authorization is a row or an entity; a state machine is a column with declared `lifecycle_state`
and `lifecycle_transition` rows; anything else is an attribute and gets no table.

`cmd/tools/check-types` (`make check-types`) enforces this. It counts the tables in `db/schema.sql` and
`migrations/`, the GraphQL types under `internal/adapter/graphql/schema/` and the packages under
`internal/domain/`, and compares them with the baseline `db/type-counts.json`. A table that is in neither the
baseline nor `db/proofs.md` fails the check. A new GraphQL type or domain package fails until the baseline is
updated on purpose (`go run ./cmd/tools/check-types -update`). Shrinking always passes. Temporary tables and
partitions are not counted.

## Typed UUIDs

Entity ids default to `uuidv7()`, so ids are ordered by creation time.

In handwritten Go every UUID is a `uuid.UUID` from `github.com/google/uuid` (also as `*uuid.UUID`,
`[]uuid.UUID` and map keys): struct fields, function parameters, JSON bodies and token claims. A malformed
value is rejected where it is decoded, not deep inside the code. Identifiers that are not UUIDs by contract,
such as OAuth client ids or external provider ids, stay strings.

`cmd/tools/check-uuid-types` (`make check-uuid-types`) scans the handwritten code for id-like fields and
parameters typed as strings. The exceptions are listed in `scripts/uuid-string-allowlist.txt`.

## Timestamps

Timestamps are `timestamptz`. The one exception is `user.password_credential_updated_at`, a `timestamp` without
time zone: it is a cursor compared, as stored, with the identity service's own value
(`internal/adapter/postgres/queries/identity_capture.sql`).

Every entity has `entity.created_at` and `entity.updated_at`. Several specialization and detail tables carry
their own `updated_at` as well (`space`, `post`, `document`, `template`, `profile`, `entity_attribute`,
`entity_actor_attribute`, `blob_replica`, `notification_delivery`).

No trigger maintains `updated_at`. The query that changes a row sets it, for example `UPDATE entity SET
updated_at = now() WHERE id IN (...)` at the end of a write statement in `internal/adapter/postgres/queries/`.
The source check `tools/gates/check_timestamps.py` (`make check-timestamps`) reads the query files and fails
when an `UPDATE` of a table that has an `updated_at` column does not set it to `now()`. It does not read SQL
function bodies.

## How the schema is maintained

| File | Role |
|---|---|
| `db/schema.sql` | The current schema: types, tables, indexes, functions, triggers, and a generated seed section. It equals `0001_initial` plus every later migration. Edited by hand, except the seed section. |
| `db/seed/` | Tab-separated row files for the declaration tables and the fixed root rows, plus `vocab-*.tsv` files listing the labels of each enum. `db/seed/inventory.tsv` says for every table whether its rows come from the migration (`migrate`), are created at run time (`instance`) or both. |
| `migrations/*.up.sql` | `0001_initial` followed by numbered migrations `NNNN_name.up.sql`, embedded in the `migrations` package. |
| `db/guard-checks.sql` | Assertions run against a freshly loaded schema. |
| `db/type-counts.json` | Baseline of tables, GraphQL types and domain packages for `check-types`. |
| `db/proofs.md` | The written argument for each table; a new table needs a section, and `scripts/check-sql-actors.py` reads its probe proofs. |

### Structural guards

The schema enforces structure, not product behaviour. Its triggers and checks keep rows well-formed: the
allowed hierarchy and nesting depth, handle grammar and reservations, hosting of root spaces, template bodies,
the pairing of spine and specialization rows, the shape of declarations, declared lifecycle transitions, and the
validity of stored attribute values. Product behaviour runs in Go. Read queries return rows as stored and Core
assembles the response; a query builds JSON only where doing it in Go would cost the database more, such as an
edit of a stored `jsonb` value or a filter operand that a `jsonb` index answers (#457).

The schema code does not grow by default: the `sql-objects` gate (`tools/gates/gates.py`, run by
`make check-gates`) fails when the number of SQL functions or their total body lines (in `db/schema.sql` and the
native extension's SQL files), or the number of triggers in `db/schema.sql`, exceed those of the merge base.

### The seed section and migrations

`cmd/tools/gen-migration` (`make gen-migration`) does two things:

1. It renders the row files under `db/seed/` into `INSERT` statements and writes them into `db/schema.sql`
   between the markers `-- BEGIN GENERATED SEED` and `-- END GENERATED SEED`. To change a seeded row, edit the
   row file and rerun the generator.
2. It refreshes the Go bootstrap catalogue from `db/seed/platform/bootstrap/`.

`go run ./cmd/tools/gen-migration -check` fails when either output is stale. It writes no migration.

`0001_initial` contains the schema and the declarations: entity types and their configuration, the hierarchy,
the attribute registry, the authorization rule rows, the other declaration tables, and the fixed root rows
listed above. It contains no user data.

Every later schema or declaration change is a new numbered up migration, written by hand beside the matching
change to `db/schema.sql` or the row files (#156). Migrations in a stable release are frozen. The `released-migrations` gate in
`tools/gates/gates.py` refuses a change to any migration up to the latest stable release tag, the removal of an
up migration, and a new migration whose number is not the next one above the target branch's latest. A merged
migration not yet in a release may be fixed in place; that changes the stamp of its version and every later one, so
a database already past it is refused until it is recreated, or brought in line and re-stamped once; a re-stamp
alone records only the new stamp (#460). A migration may also repair existing rows in the same transaction; `0003` mints the handles imported posts lacked
(#185) and `0049` clears generated group room names (#433). A new enum label and its first use go into two
consecutive migrations.

A database is initialized or upgraded with `make migrate-up DATABASE_URL=... MIGRATE_TIMEOUT=30s`, which runs
the embedded golang-migrate runner (`cmd/tools/migrate`). Each version commits its SQL, its stamp and a clean
version row in one transaction, so a failed version leaves the previous one intact and can be retried after a
fix. The stamp is a SHA-256 chained over every up body applied so far, stored as the comment on the `public`
schema (`migrations/ledger.go`). Core requires it to equal the stamp of its latest embedded version at start, so it
refuses to start on a database at an earlier version or with a different stamp (`cmd/core/boot.go`). `make migrate-down` and `migrate-down-all` are refused; a correction to a
released migration is a new up migration.

Initial data beyond the declarations is created by Go code in `internal/bootstrap`, which Core runs at every
start (`cmd/core`).

### Guard checks

`make schema-check` runs `scripts/schema-check.sh`. It needs Docker (a throwaway PostgreSQL container built
with the native authorization extension) or a database given in `LEDGER_DB`. The script:

1. verifies the generated declarations are current;
2. compares normalized schema dumps from loading `db/schema.sql` and applying the full migration chain;
3. compares every seeded table and enum with its row file under `db/seed/`, and requires every instance table
   to be empty;
4. runs `db/guard-checks.sql`, in which each named check goes through `assert_ok(name, condition)`; a false or
   `NULL` condition fails the check unless `db/evaluator-pending.tsv` lists it as waiting (the list is empty);
5. reruns the guard file with its first assertion flipped to false and requires that run to fail, which proves
   the runner detects a failing assertion.
