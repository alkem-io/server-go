# Authorization

This page describes how the server decides whether an actor may perform an action. The model is
data-driven: the rules are rows in PostgreSQL tables, the evaluator is a small set of SQL functions
plus a native PostgreSQL extension, and application code asks one kind of question, "does this
subject hold this privilege on this entity?".

Everything that can be a target of authorization is a row of the `entity` table (a space, a post, a
document, a room, a user, the platform itself, and so on). Entities form a tree through
`entity.parent_id`, rooted at the single platform entity. Every entity has an entity type
(`authz_entity_type`) and, for some types, a kind (`authz_entity_kind`).

## Where things live

| What | Where |
|---|---|
| Types, tables and SQL functions | `db/schema.sql` (section "AUTHORIZATION" and the `authz_*` objects) |
| Rule rows (source files) | `db/seed/rules/*.tsv` |
| Vocabulary labels (source files) | `db/seed/rules-vocab/vocab-authz_*.tsv` |
| Role declarations per resource type | `db/seed/types/credential_allowed_role.tsv` |
| Per-type subject and ceiling settings | `db/seed/types/entity_type_config.tsv` |
| Native evaluator | `integration/authz/native/` (`kernel.c`, the extension SQL and control file, its `Dockerfile`) |
| SQL source units and interface tables of the evaluator's surroundings | `integration/authz/*.sql`, `integration/authz/*.tsv` |
| Go boundary | `internal/app/authorization.go`, `internal/app/guard.go`, `internal/app/acting_identity.go`, `internal/adapter/postgres/scope/` |

`db/schema.sql` is the installed definition. The files under `integration/authz/` other than
`native/` are source units and interface descriptions; they are not a second installed authority.

## Vocabulary

The vocabulary is a set of PostgreSQL enum types. Each has a label file in `db/seed/rules-vocab/`.

| Enum | Meaning | Examples |
|---|---|---|
| `authz_privilege` | What can be asked for | `READ`, `READ_META`, `UPDATE`, `DELETE`, `GRANT`, `CONTRIBUTE`, `CREATE_SUBSPACE`, `FILE_UPLOAD`, `PLATFORM_LIST_SPACES` |
| `authz_relation` / `authz_credential_role` | Roles an actor can hold on an entity | `member`, `lead`, `admin`, `owner`, `associate`, `support`, `users-admin` |
| `authz_edge_name` | Named paths from an entity to related entities | `auth_source` (the parent), `creator`, `root`, `platform_child`, `ancestors`, `parent_spaces`, `host`, `account` |
| `authz_fact_name` | Typed facts a rule may read from an entity | `visibility`, `allow_subspaces`, `membership_policy`, `draft_filter` |
| `authz_audience` | Classes of subject by actor type | `anonymous`, `registered` |
| `authz_subject_match` | How a criterion matches the subject | `held`, `identity`, `audience` |
| `authz_resource_mode` | Where a criterion or predicate looks | `self`, `exact`, `edge`, `any` |

The privilege vocabulary contains no catch-all administrator privilege. Platform-level actions each
have their own privilege (`PLATFORM_USERS_ADMIN`, `PLATFORM_SETTINGS_ADMIN`,
`PLATFORM_OPERATIONS_ADMIN`, the `PLATFORM_LIST_*` and `PLATFORM_SECTION_*` families, and others).

## One privilege per action

An authorization question is a *demand*: a pair `(target, privilege)` (`authz_demand`). Every action
is gated by exactly one privilege on its declared target. A statement may batch several independent
demands, and a gate may add a condition that is not a privilege (for example a plan entitlement, see
below), but a gate never accepts "either of two privileges".

Where holders of another privilege must also pass a gate, that is expressed as data: an
`implication` row says the other privilege implies the gating one on that entity type. For example,
listing all spaces in the administration console is gated by `PLATFORM_LIST_SPACES` on the platform,
and two implication rows on `platform` make `PLATFORM_CONTENT_FULL_ACCESS` and
`PLATFORM_LICENSING_LISTS_READ` each imply it.

In the application layer, an action on an entity is checked together with `READ` on the same target
in one batch (`checkVisibleAction` in `internal/app/guard.go`): without `READ` the action answers
"not found", with `READ` but without the action's privilege it answers "forbidden".

## Subjects

### Credentials and roles

A *credential* is a held role: a row of `credential` saying that actor `actor_id` holds `role` on
entity `resource_id`. A credential may carry `expires_at`; an expired credential is not read. The
cut-off is the statement start in a read-only transaction and the transaction start otherwise.

Which roles exist on which resources is declared in `credential_allowed_role`. A row is keyed by
resource type, role and holder actor type, with an optional `resource_id` for a per-resource
overlay. It declares, among other things:

| Column | Meaning |
|---|---|
| `actor_type` | Which actor type may hold the role (`any` or one exact type) |
| `entry_modes` | How the role can be entered: `join`, `apply`, `invite` |
| `grant_privilege`, `revoke_privilege` | The one privilege needed on the resource to add or to remove the role |
| `min_holders`, `max_holders`, `count_scope` | Holder limits |
| `parent_types` | Restricts the row to resources under a parent of these types |
| `requires_entry_role` | A role the holder must also hold |
| `acts_for`, `principal_roles` | Agency, see "Acting on behalf of an actor" |
| `holders_read_privilege` | The privilege needed to read who holds the role |

`credential_role_admitted(resource, role, actor)` is the one admission predicate for assigning a
role; it selects the declaration that applies (a per-resource row wins over the type-level row, an
exact actor type wins over `any`).

Platform roles are ordinary credentials whose resource is the platform entity
(`00000000-0000-0000-0000-000000000001`): `users-admin`, `settings-admin`, `operations-admin`,
`roles-admin`, `license-manager`, `support`, `content-full-access`, `spaces-reader`,
`audit-reader`, `resource-admin` and the `feature-*` roles.

### Audiences and identity

Besides held roles, a subject is matched by:

- **Audience.** Each actor type (or, for some types, each kind) carries a list of audiences in
  `entity_type_config.authz_audiences` / `authz_kind_audiences`. A user carries `anonymous` and
  `registered`; the seeded `anonymous` actor and a guest carry `anonymous` only.
- **Identity.** The subject *is* a particular entity reached from the target: the target itself
  (`identity:self`, a user on their own record), the entity at the end of a path
  (`identity:creator`), or any actor of a given type.

### The bound acting identity

Every evaluation runs for a pair of actors bound to the database transaction: the *requester* (who
is authenticated) and the *effective* actor (who the verdict is computed for). The Go adapter sets
them as transaction-local settings `app.requester` and `app.actor`
(`internal/adapter/postgres/scope/actor.go`); a pair, once set in a transaction, cannot be replaced
by a different one. `authz_bound_identity()` reads the pair and requires both to be declared actors.
The checked entry points take no subject argument. An unauthenticated request is bound to the seeded
`anonymous` actor.

## The rule tables

Nine tables hold the policy. Their source files are the same-named TSV files in `db/seed/rules/`.

| Table | Role |
|---|---|
| `condition_group` | A named conjunction of predicates |
| `predicate` | One test: a fact, the entity type, the entity kind, or an answer, at a place, against a list of values |
| `authz_path_step` | The ordered steps that define each named path (`authz_edge_name`) |
| `criterion` | Who the subject must be: a held role, an identity, or an audience |
| `criterion_requirement` | Additional criteria that must all hold with a criterion |
| `grant_rule` | Grants a privilege on a target to subjects matching a criterion |
| `inheritance` | Lets an entity take privileges from a source entity along a path |
| `implication` | Makes one privilege produce another on the same entity |
| `eligibility_rule` | A criterion that must hold for a subject type on a target type |

`grant_rule`, `inheritance` and `implication` rows select their target by `target_type`, optionally
narrowed by `target_kind`, or by `target_id` for one specific entity. Entity-specific rows exist only
in these three tables, and since rows of each table are alternatives, an entity-specific row can
only add access. `eligibility_rule` rows are type and kind level only.

### Conditions and predicates

A condition group holds when all of its predicates hold. A predicate names a place (`node`):
`self` (the entity being evaluated), `exact` (one named entity) or `edge` (the entities at the end
of a named path). It tests one of:

- a fact name: the typed value stored for that entity in `entity_fact`;
- `entity_type` or `entity_kind` of the entity at that place;
- `answer`: whether the subject holds a given privilege on the entity at that place.

The test passes when the value is in the predicate's `values` list. A predicate over a path that
reaches several entities holds when it holds at one of them.

Example from the seed: the group `root.visibility in (active,demo,inactive)` has one predicate with
place `edge`, path `root`, fact `visibility`. It is attached to most space grants, so they apply
only while the top-level space of the tree is in one of those states.

### Paths

A path is declared in `authz_path_step` as ordered steps per `(relation, variant)`. A step has a
`kind` (`parent`, `creator`, `reference` for an `entity_reference` role, `credential` for a held
role), a `direction` (`forward`, `backward`), an optional `repeat` with a `pick` (`each`, `nearest`,
`topmost`, `terminal`), optional type filters and optional step conditions. Examples:

| Path | Declaration |
|---|---|
| `auth_source` | one `parent` step: the entity's parent |
| `ancestors` | a repeated `parent` step picking `each`: every ancestor |
| `root` | a repeated `parent` step including the origin, picking the `nearest` space whose parent is the platform |
| `platform_child` | a repeated `parent` step including the origin, picking the `nearest` ancestor-or-self whose parent is the platform, of any type: the top-level space, user, organization or template the node lives under, or the `tombstones` umbrella for everything a space deletion moved there |

A deleted space is moved under the `tombstones` umbrella (see [Data model](data-model.md#the-tombstones-umbrella)),
and the rows name that node nowhere, so nothing is granted through it. The rules that give access without a role,
such as a post, task or document creator reading their own content, are the ones that would otherwise keep
working below the umbrella. Each of them carries a condition on `platform_child.entity_type` that lists the live
platform children, so the rule stops matching once the node's `platform_child` is `tombstones`. A type newly
placed directly under the platform has to be added to those lists; the guard checks in `db/guard-checks.sql` fail
until it is.

### Criteria

| `subject_match` | Matches when |
|---|---|
| `held` | the subject holds `relation` on the resource selected by `mode`: the target (`self`), a fixed entity (`exact`), or an entity on a path (`edge`), optionally of `resource_type` |
| `identity` | the subject is the target (`self`), is the entity on a path (`edge`), or is any actor of `resource_type` (`any`) |
| `audience` | the subject's actor type carries `audience` |

A criterion may carry its own condition group. `criterion_requirement` rows add leaf criteria that
must all hold as well; a required criterion has no requirements of its own. Examples from the seed:
`member@self` (holds `member` on the target), `admin@parent_spaces:space` (holds `admin` on a space
along `parent_spaces`), `users-admin@platform` (holds `users-admin` on the platform entity),
`identity:creator`, `audience:registered`.

### Grant rules

A grant rule says: on targets of this type (and kind, or this one entity), a subject matching
`criterion` gets `privilege`, while the rule's optional `condition` holds at the target. The
`cascade` flag decides whether the grant can be handed down to other entities through inheritance.

| target | criterion | privilege | cascade | condition |
|---|---|---|---|---|
| `space` | `member@self` | `READ` | true | `root.visibility in (active,demo,inactive)` |
| `space` | `admin@self` | `UPDATE_NAMEID` | false | `root.visibility in (active,demo,inactive)` |
| `user` | `users-admin@platform` | `READ_USER_PII` | true | none |

### Inheritance

An inheritance row says: an entity of this type takes privileges from the entities at the end of
`edge`, except the privileges listed in `excluded`, while its optional condition holds. Only
cascading grants flow: the source hands a privilege down when a cascading grant gives it there, or
when the source itself inherits it. A non-cascading grant applies at its own entity only.

| target | edge | excluded | condition |
|---|---|---|---|
| `document` | `auth_source` | none | none |
| `template` | `auth_source` | `PUBLIC_SHARE` | none |
| `room` | `auth_source` | `GRANT` | `auth_source.entity_type in (space,post,document)` |

In the source file, `excluded` may be written as `ALL-{X,...}`, meaning every privilege except the
listed ones; the generator expands it.

### Implication

An implication row says: on this target, holding `source` gives `output`, while the optional
condition holds. Examples: on `space`, `READ` implies `READ_META`; on `post`, `CREATE` implies
`CONTRIBUTE` under a condition on the post's parent type and kind; on `platform`,
`PLATFORM_USERS_ADMIN` implies `PLATFORM_LIST_USERS`.

Implications are applied in one pass over the *base* set, which is what grants and inheritance give
on that entity. They are not transitive: if `A` implies `B` and `B` implies `C`, holding only `A`
does not give `C` unless a row says `A` implies `C`.

### Eligibility

An eligibility row names a subject type (and optionally kind), a target type (and optionally kind)
and a criterion. Every row that matches the subject and the target must hold at the target for a
positive answer to stand. Eligibility never grants anything; it is the one table whose rows narrow.
The seeded rule set contains no eligibility rows.

## How a verdict is computed

For a subject and one demand `(n, p)`:

1. **Mask.** If the subject acts under a delegation mask, `p` must be covered by the mask and `n`
   must be a listed resource or a descendant of one (see below). Otherwise the verdict is false.
2. **Ceiling.** If the target's type declares `entity_type_config.privilege_ceiling`, `p` must be in
   it. `NULL` means unbounded and an empty list denies everything (the seed uses `{READ_META}` for
   parked actors and `{}` for tombstones).
3. **Base.** `p` is in the base set when some applicable grant rule for `p` matches (criterion,
   requirements and conditions hold at `n`), or some applicable inheritance row that does not exclude
   `p` has a source on its path that hands `p` down.
4. **Implication.** If not in the base set, `p` holds when some applicable implication row with
   output `p` has its condition true and its `source` privilege in the base set of `n`.
5. **Eligibility.** A positive result from step 3 or 4 stands only if every matching eligibility row
   holds at `n`.

Within a table, rows are alternatives: one matching row is enough. Inputs come from one snapshot.

A held role is matched directly, or through one hop of agency: a live actor `X` holds the role on
the resource, the subject holds an acting role on `X`, and the role declaration for `X`'s type lists
that acting role in `principal_roles`. For example, the `owner` role on an account held by an
organization declares `principal_roles` `{admin,owner}`, so a user who is `admin` or `owner` of that
organization matches criteria that ask for the account's `owner`.

## Acting on behalf of an actor

The requester and the effective actor may differ. `authz_subject_of(requester, effective)` admits
the pair in one of two ways and otherwise refuses it (SQLSTATE `42501`).

| Mechanism | Source | Effect on verdicts |
|---|---|---|
| Structural agency | The requester holds, on the effective actor, a role declared with `acts_for` in `credential_allowed_role`, and the effective actor's type is `principal_capable` (`actor_acts_for`) | The effective actor's full verdicts |
| Explicit grant | An `entity_actor_attribute` row between the two actors whose attribute type is flagged `authz_masks_acting`, carrying an `authz_delegation_mask` (`delegation_grant_for`) | The effective actor's verdicts narrowed by the mask |

A delegation mask has `all_privileges` or a `privileges` list, and an optional `resources` list. A
listed resource covers its descendants; a `NULL` list places no resource limit; an empty list admits
nothing. The mask is a per-verdict constraint and does not add anything the effective actor lacks.
Its `reveal_performer` flag does not affect verdicts: the application uses it to decide whether
writes are attributed to the requester or to the effective actor
(`ActingIdentity.Attributed` in `internal/app/acting_identity.go`).

Both actors must be active. An actor acting as itself must be live to be admitted.

## Entitlements are not privileges

A plan entitlement states what a licence plan allows an account or a space to use. It is stored in
`license_plan`, `plan_entitlement` and `plan_assignment`, declared per entitlement in the `account`
type's options, and computed by `account_entitlements()`. It is not part of the privilege
vocabulary and is never produced by a rule row.

A gate that needs an entitlement keeps its one privilege and adds the entitlement check. Requesting
a document signature, for example, requires `CONTRIBUTE` and then the signing entitlement of the
document's space; the two failures are distinct errors (`ErrForbidden` and `ErrEntitlement`,
`internal/app/signing.go`).

## The evaluator

### Native kernel

`integration/authz/native/kernel.c` is a PostgreSQL C extension, `authz_v01_native`, built for
PostgreSQL 18.6 by `integration/authz/native/Dockerfile`. It reads the rule tables, entities, facts
and credentials directly and answers a stream of `(subject, target, privilege)` questions over one
snapshot.

- Type-level and kind-level rule rows are compiled into a *program* once per database connection.
  Rows that name a specific entity, facts, credentials and per-resource role declarations are read
  on every call.
- The kernel names no label of any vocabulary. Entity types, kinds, privileges, roles, paths and
  facts reach it only as rows, so adding one of them, or changing a rule, changes rows and not
  evaluator code.
- An edge criterion whose path is a single credential step, such as `READ_ACTOR_ACCOUNT` through
  a space that both actors belong to, is answered from the subject's side when that side is small.
  If the subject holds at most eight anchors of the criterion's role and type, counting the ones its
  acting principals lend it, the kernel tests only those anchors against the target's credentials.
  A heavily connected target's other memberships are then never read. Above eight anchors, and for
  proofs and holder questions, it follows the target's path instead (#289).

The extension exposes these functions; `EXECUTE` is revoked from `PUBLIC` on all of them.

| Function | Purpose |
|---|---|
| `authz_native_check(subject, demands, proofs)` | Verdicts for one subject and a set of demands |
| `authz_subtree_batch(root, ...)` | One page of an entity's subtree with the bound identity's privileges on each node |
| `authz_holders(targets, privileges, subject_matches, candidates)` | The inverse question: which actors hold a privilege on the targets |
| `authz_native_carrier(entity)` | Kind and liveness of an entity, read from its type's declared columns |
| `authz_native_stats()` | Scan and row counters of the kernel's inputs |

`authz_subtree_batch` walks the subtree structurally in id order, independent of verdicts, and
returns ids and privilege arrays only, within a bounded number of visits per call. It serves the
paged subtree reads in `internal/adapter/postgres/queries/` (`subtree.sql`, the generated
navigation and forum reads).

`authz_holders` refuses questions whose answer would be every actor of a class (an audience
criterion, or an identity criterion that names no entity) unless a bounded `candidates` list is
supplied.

### SQL entry points

| Function | Purpose |
|---|---|
| `authz_evaluate(demands, proofs)` | The checked entry: evaluates demands for the bound acting identity |
| `authz_evaluate_bound(binding, demands, proofs)` | The same for an explicit binding, which must equal the bound pair |
| `authz_demands(demands)` | Validates and de-duplicates a demand array |
| `authz_subject_of(requester, effective)` | Builds the subject (actor, liveness, audiences, mask) and admits the acting pair |
| `authz_public_read(targets)` | Annotates whether the public actor type could read the targets; it never changes the bound identity |
| `authz_file_access(...)`, `file_read_set(...)`, `file_access_set(...)` | File verdicts, see below |

A missing or malformed bound identity raises SQLSTATE `AKZ01`; an invalid demand raises `22023`.
Each decision row is `(target, privilege, allowed, proofs)`.

Proofs (the grant, criterion, origin, path and implication behind a positive verdict) are produced
only for the access inspector, the `inspectAccess` GraphQL mutation. It requires
`PLATFORM_OPERATIONS_ADMIN` on the platform and writes an audit entry
(`internal/app/access_inspection.go`).

### Go boundary

`app.BoundAuthorization.EvaluateAuthorization` (`internal/app/authorization.go`) is the port; the
PostgreSQL scope implements it on the caller's bound transaction. `AuthzGuard`
(`internal/app/guard.go`) answers privilege checks for the bound effective actor and refuses a
subject other than that actor. Privilege names in Go are plain strings validated against the
database enum at the adapter boundary.

GraphQL fields that return a set of privileges (`privileges` on the `can` types,
`Viewer.platformPrivileges`, `inspectAccess`) are answered by the same evaluator for the same
subject and target.

## Reading a file

Files, storage buckets and file references are not entities and carry no rules of their own. A file
read is one SQL verdict keyed by the file id (`authz_file_access` in `db/schema.sql`), composed from
the evaluator's verdicts on the file's owner and the file's own row. A file is readable when any of
these holds:

- the bound identity has `READ` on the file's owner entity (`file.owner_entity_id`);
- the file fills one of the owner's profile face slots (`avatar`, `banner`, `banner_wide`, `card`)
  and the bound identity has `READ_META` on the owner;
- the effective actor created the file (`file.created_by`), acting as itself or through structural
  agency.

A bucket is the storage-administration unit, keyed by the entity it belongs to
(`storage_bucket.entity_id`). `FILE_DELETE` on that entity gives `can_admin` on the bucket's files,
and the creator or an administrator may read a file's upload metadata. Reading never goes through
the bucket.

The file service (`cmd/file`) keeps no verdict state. It asks core before serving bytes at
`/api/files/{id}`. Core may reuse a definitive file verdict for the same actor, file and occurrence
for up to ten seconds (`FileVerdictTTL` in `internal/app/file_access.go`).

## The system actor

The platform's own services act as one seeded actor: the entity
`00000000-0000-0000-0000-00000000000b`, of type `service_actor`, handle `core`, a child of the
platform (`db/seed/platform/entity.tsv`, `db/seed/platform/agent.tsv`). It is the `created_by` of
the seeded platform rows, and core passes it as `CoreServiceActor` to stamp records and audit
entries that the system itself creates (for example identity provisioning, retention and lifecycle
completion). The seed gives it no credentials (`db/seed/platform/credential.tsv` has no rows).

## How rule rows reach the database

1. The source of truth is the TSV files in `db/seed/` (`rules/`, `rules-vocab/`, `types/`,
   `platform/`, `attributes/`). Rule rows are written with readable natural keys, for example the
   criterion `member@self` or the condition `root.visibility in (active,demo,inactive)`. The columns
   `basis`, `note` and `needs` document a row and are not loaded.
2. `make gen-migration` (`cmd/tools/gen-migration`) renders those files into the generated seed
   section of `db/schema.sql`, between the `BEGIN GENERATED SEED` and `END GENERATED SEED` markers.
   Rule tables are inserted in dependency order (`condition_group`, `predicate`, `criterion`,
   `criterion_requirement`, `grant_rule`, `inheritance`, `implication`, `eligibility_rule`,
   `authz_path_step`), natural keys are replaced by `bigint` ids assigned in file order, and
   references between rule rows are resolved to those ids.
3. `make migrate-up` (`cmd/tools/migrate`) applies the numbered migration chain. The initial version installs
   `authz_v01_native`, so the database image must contain the native library. Declaration changes after a
   release go in a new migration.
4. `go run ./cmd/tools/gen-migration -check` (part of `make drift-checks`) fails when the generated
   section no longer matches the source files.

Because the kernel compiles type-level rows once per connection, a change to them takes effect
through a migration or seed change followed by new database connections.
