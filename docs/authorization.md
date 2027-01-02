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
| Rule rows (source files) | the nine rule-table files in `db/seed/rules/` |
| Vocabulary labels (source files) | `db/seed/rules-vocab/vocab-authz_*.tsv` |
| Role declarations per resource type | `db/seed/types/credential_allowed_role.tsv` |
| Per-type subject and ceiling settings | `db/seed/types/entity_type_config.tsv` |
| Native evaluator | `integration/authz/native/` (`kernel.c`, the extension SQL and control file, its `Makefile` and `Dockerfile`) |
| Go boundary | `internal/domain/credential/` (`Privilege`, `AccessReader`), `internal/app/guard.go`, `internal/app/authorization.go`, `internal/app/acting_identity.go`, `internal/adapter/postgres/scope/` |
| Verdict routes for other services | `internal/adapter/http/document_files.go`, `internal/adapter/http/live_access.go` |

`db/schema.sql` is the installed definition. `integration/authz/vocabulary.sql` is an older copy of a
few vocabulary enums that one test loads as a fixture; it is not installed.

## Vocabulary

The vocabulary is a set of PostgreSQL enum types. Each has a label file in `db/seed/rules-vocab/`.

| Enum | Meaning | Examples |
|---|---|---|
| `authz_privilege` | What can be asked for | `READ`, `READ_META`, `UPDATE`, `DELETE`, `GRANT`, `CONTRIBUTE`, `CREATE_SUBSPACE`, `FILE_UPLOAD`, `PLATFORM_LIST_SPACES` |
| `authz_relation` / `authz_credential_role` | Roles an actor can hold on an entity (`authz_credential_role` is a domain over `authz_relation` listing the roles a credential may carry) | `member`, `lead`, `admin`, `owner`, `associate`, `support`, `users-admin` |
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
the exact total of the administration console's list of all spaces is gated by
`PLATFORM_LIST_SPACES` on the platform (the rows themselves are admitted space by space), and two
implication rows on `platform` make `PLATFORM_CONTENT_FULL_ACCESS` and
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
| `acts_for`, `principal_roles` | Agency, see "Acting on behalf of an actor" and "How a verdict is computed" |
| `holders_read_privilege` | The privilege needed to read who holds the role |

`credential_role_admitted(resource, role, actor_type)` is the one admission predicate for assigning a
role; it selects the declaration that applies (a per-resource row wins over the type-level row, an
exact actor type wins over `any`). The insert trigger on `credential` applies it, so a role the
declarations do not admit for the holder's type is refused (SQLSTATE `AKR01`). A parked actor's
type has no role declarations, so a parked actor cannot hold a credential (#112). How roles are
entered, limited and changed is described in
[Actors and membership](actors-and-membership.md#roles-and-credentials).

Platform roles are ordinary credentials whose resource is the platform entity
(`00000000-0000-0000-0000-000000000001`): `users-admin`, `settings-admin`, `operations-admin`,
`roles-admin`, `license-manager`, `support`, `content-full-access`, `spaces-reader`,
`audit-reader`, `resource-admin` and the `feature-*` roles. Every platform role row must name a
`holders_read_privilege`: listing the holders of a platform role asks `PLATFORM_ROLE_HOLDERS_READ`,
and of a `feature-*` role `FEATURE_ROLE_HOLDERS_READ`. What each platform role grants is listed in
[Actors and membership](actors-and-membership.md#platform-roles-and-administration).

### Audiences and identity

Besides held roles, a subject is matched by:

- **Audience.** Each actor type (or, for some types, each kind) carries a list of audiences in
  `entity_type_config.authz_audiences` / `authz_kind_audiences`. A user carries `anonymous` and
  `registered`; the seeded `anonymous` actor and a guest carry `anonymous` only; a parked actor
  carries none.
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
`anonymous` actor (`00000000-0000-0000-0000-000000000008`).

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
until it is. The creator clause of the file read rule (see "Reading a file") is not a rule row, so an uploader
keeps reading their own files below the umbrella.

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
| `document` | `auth_source` | `INVITE` | none |
| `template` | `auth_source` | `PUBLIC_SHARE`, `INVITE` | none |
| `room` | `auth_source` | `GRANT`, `INVITE` | `auth_source.entity_type in (space,post,document)` |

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
   `parked_actor` and `{}` for `tombstone`).
3. **Base.** `p` is in the base set when some applicable grant rule for `p` matches (criterion,
   requirements and conditions hold at `n`), or some applicable inheritance row that does not exclude
   `p` has a source on its path that hands `p` down.
4. **Implication.** If not in the base set, `p` holds when some applicable implication row with
   output `p` has its condition true and its `source` privilege in the base set of `n`.
5. **Eligibility.** A positive result from step 3 or 4 stands only if every matching eligibility row
   holds at `n`.

Within a table, rows are alternatives: one matching row is enough. Inputs come from one snapshot.

A held role is matched directly, or through one lent hop. In the lent hop a live actor `X` of a
principal-capable type holds the role on the resource, and the subject holds a role `a` on `X`, where:

- the declaration of the role on the resource for `X`'s type lists `a` in `principal_roles` (a row
  that leaves `principal_roles` `NULL` takes the holding type's `authz_principal_roles`; `{}` lends
  nothing), and
- `X`'s declaration of `a` for the subject's type has `acts_for`.

For example, the `owner` role on an account held by an organization declares `principal_roles`
`{admin,owner}`, so a user who is `admin` or `owner` of that organization matches criteria that ask
for the account's `owner`. The `member` row on a space for any actor type leaves `principal_roles`
`NULL` and the space type declares `{admin,lead}`, so a space that is a member of another space lends
that membership to its own admins and leads.

## Acting on behalf of an actor

The requester and the effective actor may differ. `authz_subject_of(requester, effective)` builds
the subject the evaluator uses and admits the pair in one of two ways; otherwise it refuses it
(SQLSTATE `42501`).

| Mechanism | Source | Effect on verdicts |
|---|---|---|
| Structural agency | The requester holds, on the effective actor, a role declared with `acts_for` in `credential_allowed_role`, and the effective actor's type is `principal_capable` (`actor_acts_for`). Seeded: `admin` and `owner` of an organization, `admin` and `lead` of a space | The effective actor's full verdicts |
| Act-as grant | An `entity_actor_attribute` row between the two actors whose attribute type is flagged `authz_masks_acting` (the seeded `core.delegation_grant`), carrying an `authz_delegation_mask` (`delegation_grant_for`) | The effective actor's verdicts narrowed by the mask |

A delegation mask has `all_privileges` or a `privileges` list, and an optional `resources` list. A
listed resource covers its descendants; a `NULL` list places no resource limit; an empty list admits
nothing. The mask is a per-verdict constraint and does not add anything the effective actor lacks.
Its `reveal_performer` flag does not affect verdicts: the application uses it to decide whether
writes are attributed to the requester or to the effective actor
(`ActingIdentity.Attributed` in `internal/app/acting_identity.go`). No API writes act-as grants
yet; the evaluator and the attribution read any that exist
(`internal/adapter/postgres/queries/act_as.sql`).

Both actors must be active. An actor acting as itself must be live to be admitted. Which operations
take an `onBehalfOf` argument, and how their writes and audit entries name both actors, is described
in [Actors and membership](actors-and-membership.md#acting-on-behalf-of-another-actor).

## Entitlements are not privileges

A plan entitlement states what a licence plan allows an account or a space to use. It is stored in
`license_plan`, `plan_entitlement` and `plan_assignment`, declared per entitlement in the `account`
type's options, and computed by `account_entitlements()`. It is not part of the privilege
vocabulary and is never produced by a rule row.

A gate that needs an entitlement keeps its one privilege and adds the entitlement check. Requesting
a document signature, for example, requires `CONTRIBUTE` and then the signing entitlement of the
document's space; the two failures are distinct errors (`domain.ErrForbidden` and
`domain.ErrEntitlement`, `internal/app/signing.go`).

## The evaluator

### Native kernel

`integration/authz/native/kernel.c` is a PostgreSQL C extension, `authz_v01_native` (shared library
`algebra_native_v01`). Its install script refuses any server other than PostgreSQL 18.6 (SQLSTATE
`0A000`), and `integration/authz/native/Dockerfile` builds it into a PostgreSQL 18.6 image. It reads
the rule tables, entities, facts and credentials directly and answers a stream of
`(subject, target, privilege)` questions over one snapshot.

- Type-level and kind-level rule rows, the type configuration and the type-level role declarations
  are compiled into a *program* at a connection's first call and kept for the life of the
  connection. Only catalog invalidations drop it: DDL on a table the program reads, a new enum label
  or a changed type. Inserting or deleting rule rows does not, so changed type-level rows reach
  connections opened after the change.
- Rows that name a specific entity, facts, credentials and per-resource role declarations are read
  on every call.
- The kernel names no label of any vocabulary. Entity types, kinds, privileges, roles, paths and
  facts reach it only as rows, so adding one of them, or changing a rule, changes rows and not
  evaluator code.

A call is evaluated set-wise:

- **Passes.** Each open question is answered from what has been read so far or records the keys it
  still needs. The kernel then reads all recorded keys in batched index scans (at most 8,192 keys per
  scan) and passes again, until no question is open.
- **Many targets.** With 64 or more distinct targets, the type-level grants that cannot fire for the
  subject are set aside once per call. With as many targets, and always in the subtree walk, a held
  criterion whose path leaves the target's chain of ancestors is driven from the subject's own
  credentials (its *anchors*): the path is walked back from the resources the subject holds the role
  on, instead of forward from every target, when there are at most a tenth as many anchors as open
  targets.
- **Few anchors.** Where that walk back does not apply, an edge criterion whose path is a single
  credential step, such as `READ_ACTOR_ACCOUNT` through a space that both actors belong to, is
  answered from the subject's side when that side is small: at most eight anchors of the
  criterion's role and type in all, counting the ones its acting principals lend it. Each read
  behind that answer stops after eight credential rows, expired rows included: the subject's own
  anchors, its principals and each principal's anchors. Within those bounds the kernel tests only
  those anchors against the target's credentials, so a heavily connected target's other memberships
  are never read. Past any of them, and for proofs and holder questions, it follows the target's
  path instead (#289).
- **Lending.** A held role is matched through at most one lent hop (see "How a verdict is
  computed"). With many open targets, a subject with at most eight principals of the needed type has
  those probed by key; otherwise the resource's holders of that type are read.
- **Holders.** `authz_holders` answers the inverse question. It records which roles on which
  resources, and which identities, the rules ask about, and evaluates the holders of those exactly.
- **Proofs.** When proofs are asked, every alternative is explored, and each allowed decision
  carries the proofs behind it: grant, criterion, origin, privilege, the path from origin to target,
  base privilege and implication.
- **Cancellation.** Every data-dependent loop checks for query cancellation on each iteration.

The extension exposes these functions; `EXECUTE` is revoked from `PUBLIC` on all of them.

| Function | Purpose |
|---|---|
| `authz_native_check(subject, demands, proofs)` | One verdict per unique (target, privilege) pair, ordered by target UUID then privilege enum order. An unknown target is denied. |
| `authz_subtree_batch(root, ...)` | One page of an entity's subtree with the bound identity's privileges on each node |
| `authz_holders(targets, privileges, subject_matches, candidates)` | The inverse question: which actors hold a privilege on the targets |
| `authz_native_carrier(entity)` | Kind and liveness of an entity, read from its type's declared columns (`authz_kind_column`, `authz_status_column`) |
| `authz_native_stats()` | For the connection's last call: scans, rows read and duration per input table, and counters such as nodes fetched, passes and compile time |

`authz_subtree_batch` walks the subtree structurally in id order, independent of verdicts, and
returns ids and privilege arrays only, visiting at most seven nodes per page row in one call. With
`p_anonymous` it also returns what the public actor may do on each node (see `authz_public_read`
below), evaluated without the subject's mask. It serves the paged subtree reads in
`internal/adapter/postgres/queries/` (`subtree.sql`, the generated navigation and forum reads).

`authz_holders` checks the bound identity first. Without candidates it refuses (SQLSTATE `0A000`) a
question whose answer would be every actor of a class or would read an actor's credentials outside
the target's chain: an audience criterion, an identity criterion that names no entity, or a path with
a forward credential step. With a `candidates` list only those actors are evaluated, each acting as
itself, and a candidate that is not a live actor is left out. Product queries either pass candidates
or ask for `held` matches only (the Matrix room roster).

### SQL entry points

| Function | Purpose |
|---|---|
| `authz_evaluate(demands, proofs)` | The checked entry: evaluates demands for the bound acting identity. `proofs` must be false; true is refused (`0A000`) |
| `authz_subject_of(requester, effective)` | Builds the subject (actor, liveness, audiences, mask) and admits the acting pair |
| `authz_subject_row(actor)` | The subject of one actor acting as itself, without admission |
| `authz_public_read(targets)` | Annotates whether the public actor (the one actor of the type that declares `authz_public_annotation`, the `anonymous` actor) could read the targets; it never changes the bound identity |
| `authz_file_access(...)`, `file_read_set(...)`, `file_access_set(...)`, `matrix_media_access(...)` | File and Matrix media verdicts, see below |

A missing or malformed bound identity raises SQLSTATE `AKZ01`; an invalid demand raises `22023`; an
acting pair that is not admitted raises `42501`. Each decision row is
`(target, privilege, allowed, proofs)`.

Proofs are produced only for the access inspector, the `inspectAccess(actor, target)` GraphQL
mutation. It requires `PLATFORM_OPERATIONS_ADMIN` on the platform, evaluates every privilege of the
vocabulary for the named actor acting as itself on the target, and returns the allowed privileges
and, when selected, their proofs. For a parked or inactive actor it returns no privileges and a
`subjectReason` (`PARKED` or `INACTIVE`). Each call writes an audit entry
(`internal/app/access_inspection.go`, `internal/adapter/postgres/queries/access_inspection.sql`).

### Go boundary

`AuthzGuard` (`internal/app/guard.go`) answers privilege checks for the bound effective actor and
refuses a subject other than that actor. It takes privileges as `credential.Privilege`
(`internal/domain/credential/access.go`), an opaque type whose values come only from accessor
functions generated from the `authz_privilege` enum (`privilege.gen.go`, written by
`make gen-privileges`) or from `ParsePrivilege`, which refuses a label the schema does not declare.
A misspelt privilege at a call site does not compile (#30).

`app.BoundAuthorization.EvaluateAuthorization` (`internal/app/authorization.go`) is the demand-level
port; the PostgreSQL scope implements it on the caller's bound transaction with one `authz_evaluate`
call. Most reads state their demands inside the sqlc query itself.

Code that decides for an actor other than the request's own passes that actor explicitly. The access
inspector and the chat e-mail digest's room check call `authz_native_check` with that actor acting as
itself (`authz_subject_row`, or `authz_subject_of(actor, actor)`). Notification intake's recipients,
live access rechecks, the Matrix room roster, offers, virtual contributor invocations, mention
candidates and room moderation ask `authz_holders`, with the actors as candidates where they are known. Only the files listed in `tools/gates/authz-single-path.tsv` may call an evaluator
entry point directly (see [Development](development.md#source-gates)).

GraphQL fields that return a set of privileges (`privileges` on the `can` types,
`Viewer.platformPrivileges`, `inspectAccess`) are answered by the same evaluator for the same
subject and target.

## Verdicts for other services

File and Collaboration do not evaluate. They ask Core on its internal listener and name the actor in
the request body. A request that also carries a browser credential (`Cookie` or `Authorization`) is
refused, so the actor has one source. File's Matrix media routes are the exception: they ask
`/internal/matrix/media/*` and pass the gateway's `X-Alkemio-Request-Context` header on instead of an
actor in the body.

| Route | Answers |
|---|---|
| `POST /internal/authz/entity` | One privilege on one entity for the stated actor (`EntityAuthzCheckService`, `internal/app/file_check.go`). An empty privilege answers 400; an undeclared one is denied (403). |
| `POST /internal/authz/file` | The file read verdict, optionally for one occurrence (see "Reading a file"). |
| `POST /internal/authz/live-access` | Live access levels for document and actor pairs (see "Live access rechecks"). |

## Live access rechecks

A document session or an Office token is admitted with a verdict when it opens and then stays
open. So that a lost grant ends it, the writes that can change access record an access change, and
the services holding live sessions ask Core again.

- A write records the scope it changes in its own transaction (`writeAccessChanges` in
  `internal/adapter/postgres/access_change.go`), and the commit carries one `access.changed.v1`
  outbox fact per scope: an actor, or the subtree of an entity. A platform-wide change replaces the
  other scopes of the same write. Which change names which scope, and how the facts are delivered, is
  described in [Events, notifications and search](events-notifications-search.md#one-durable-consumer-per-capability).
- Collaboration and File send Core the (document, actor) pairs of their live sessions and stored
  Office tokens, only that actor's pairs for an actor fact, in requests of at most 100 pairs
  (`FileCoreClient.LiveAccess` in `internal/adapter/http/live_access.go`).
- Core answers each pair with a level, computed by `ReadLiveAccess`
  (`internal/adapter/postgres/queries/live_access.sql`). It runs one `authz_holders` evaluation of
  `READ` and `UPDATE_CONTENT` over the requested documents, with the requested actors as candidates,
  so each actor is judged as itself. Documents asked about the same actors share one statement
  (`Store.LiveAccess`, `internal/adapter/postgres/document_session.go`).
- The level is `edit` with both privileges, `read` with `READ` only, and `none` without `READ`. An
  expired guest and a document that no longer exists get `none`. A document outside a subtree fact's
  subtree answers `unchanged`. The route binds the core service actor as its own identity.
- A session or token loses on `none`, and on `read` when it edits. Collaboration ends such a session
  and File deletes such a token (see [Files and documents](files-and-documents.md#office-documents-wopi)).

## Reading a file

Files, storage buckets and file references are not entities and carry no rules of their own. A file
read is one SQL verdict keyed by the file id (`authz_file_access` in `db/schema.sql`), composed from
the evaluator's verdicts on the file's owner and the file's own row. A file is readable when any of
these holds:

- the bound identity has `READ` on the file's owner entity (`file.owner_entity_id`);
- the file fills one of the owner's profile face slots (`avatar`, `banner`, `banner_wide`, `card`)
  and the bound identity has `READ_META` on the owner;
- the effective actor created the file (`file.created_by`), acting as itself or through structural
  agency; an act-as grant does not extend this clause.

A file with no owner is readable by its creator only. A deleted file has no row, so nothing reads it.
When the request names an occurrence (an owner and a slot), the named owner must also be readable
(`READ`, or `READ_META` for a face slot) and the file must occur exactly once in that slot of that
owner; more than one match is an ambiguity error.

Matrix media is read through its `mxc://` locator (`matrix_media_access`). A locator posted in a room
is readable with `READ` on that room while a message of the room still carries the file through that
locator. An avatar locator is readable with `READ` or `READ_META` on its owner, plus any privilege the
owner's type declares for its avatar field, while the file is still the owner's avatar and the type
declares no fixed face. The creator reads their own file through any locator, as above.

A bucket is the storage-administration unit, keyed by the entity it belongs to
(`storage_bucket.entity_id`). `FILE_DELETE` on that entity gives `can_admin` on the bucket's files,
and the creator or an administrator may read a file's upload metadata. Reading never goes through
the bucket.

The file service (`cmd/file`) keeps no verdict state. It asks core before serving bytes at
`/api/files/{id}`. Core may reuse a definitive file verdict for the same actor, file and occurrence
for up to ten seconds (`FileVerdictTTL` in `internal/app/file_access.go`). How downloads and uploads
work is described in [Files and documents](files-and-documents.md#reading-a-file).

## The system actor

The platform's own services act as one seeded actor: the entity
`00000000-0000-0000-0000-00000000000b`, of type `service_actor`, handle `core`, a child of the
platform (`db/seed/platform/entity.tsv`, `db/seed/platform/agent.tsv`). It is the `created_by` of
the seeded platform rows. Core looks it up by its handle at start (`coreServiceActor` in
`cmd/core/boot.go`) and passes it as `CoreServiceActor` to stamp records and audit entries that the
system itself creates (for example the start-up seed, identity provisioning, retention and lifecycle
completion). It is attribution, not a grant: the seed gives it no credentials
(`db/seed/platform/credential.tsv` has no rows). The live-access route binds it as the request's
identity, but the levels it returns are those of the actors named in the request.

## How rule rows reach the database

1. The source of truth is the TSV files in `db/seed/` (`rules/`, `rules-vocab/`, `types/`,
   `platform/`, `attributes/`). Rule rows are written with readable natural keys, for example the
   criterion `member@self` or the condition `root.visibility in (active,demo,inactive)`. The columns
   `basis`, `note` and `needs` document a row and are not loaded. The other files in
   `db/seed/rules/` (`capabilities.tsv`, `placement.tsv`, `stamped-rows.json`) record where rows came
   from and are not loaded either.
2. `make gen-migration` (`cmd/tools/gen-migration`) renders those files into the generated seed
   section of `db/schema.sql`, between the `BEGIN GENERATED SEED` and `END GENERATED SEED` markers.
   Rule tables are inserted in dependency order (`condition_group`, `predicate`, `criterion`,
   `criterion_requirement`, `grant_rule`, `inheritance`, `implication`, `eligibility_rule`,
   `authz_path_step`), natural keys are replaced by `bigint` ids assigned in file order, and
   references between rule rows are resolved to those ids. A row removed after a release stays in its
   file with its key prefixed `retired:`. It renders nothing but keeps its place, so the rows after it
   keep their ids.
3. The same change goes into the next numbered migration, `migrations/NNNN_description.up.sql`,
   written with the ids the generator assigns. For example `0038_resource_admin_renames_spaces.up.sql`
   inserts one `grant_rule` row, and `0025_organization_deleters.up.sql` deletes two grant rules and
   adds two implications. Released migrations are never edited, and a new one takes the next number
   after the target branch's last. `make schema-check` applies the whole chain to an empty database
   and requires the result to equal `db/schema.sql`, and every seeded table to equal its row file, so
   the migration and the row files cannot drift apart. A migration that changes what the rules grant in direct or
   group rooms also marks the rooms it affects (`UPDATE room SET change_tx=pg_current_xact_id()`), so a continuing
   sync reads them again ([Messaging and Matrix](messaging-and-matrix.md), #325).
4. `make migrate-up MIGRATE_TIMEOUT=30s` (`cmd/tools/migrate`) applies the pending versions; each commits its SQL,
   fingerprint and version row in one transaction. The initial version installs `authz_v01_native`,
   so the database image must contain the native library. `go run ./cmd/tools/gen-migration -check`
   (part of `make drift-checks`) fails when the generated section no longer matches the source files.

The general procedure is in [Data model](data-model.md#the-seed-section-and-migrations) and
[Development](development.md#append-only-migrations).

Because the kernel compiles type-level rows once per connection and a row change does not invalidate
that, changed rules take effect on connections opened after the migration. Run the migration before
the new Core starts, as for any migration.

## Checks on changes

A pull request that changes a file under `db/seed/rules/` or `integration/authz/native/` fails the
`authz-approval` workflow until the maintainer has approved its head commit. The evaluator functions
in `db/schema.sql` fall under the same rule ([AGENTS.md](../AGENTS.md)), though the workflow does not see
them.

Other checks protect the same ground: the `authz-single-path`, `check-sql-actors`, `sql-objects` and
`kernel-loops` source gates, the migration history check (`tools/gates/gates.py released-migrations`)
and the guard checks in `db/guard-checks.sql` run by `make schema-check`. What each enforces is
described in [Development](development.md#source-gates).
