# Spaces and their content

This page describes how the server models collaboration content: spaces and subspaces, the stages that organise a space's page, posts and their kinds, forms and responses, the descriptive data ("about") of a space, the forum, the catalogues (innovation packs and hubs), and templates. It also covers how spaces are created, moved, converted and retired, and how the GraphQL API reads this content.

The sources of truth are:

| What | Where |
|---|---|
| Tables, triggers, SQL functions, seeded rows | `db/schema.sql` |
| Type declarations as seed data | `db/seed/types/`, `db/seed/attributes/` |
| Use cases (one file per intent family) | `internal/app/` |
| Kind-specific behaviour of posts | `internal/kind/` |
| GraphQL schema | `internal/adapter/graphql/schema/*.graphql` |
| SQL queries | `internal/adapter/postgres/queries/` |
| Start-up seeding of default templates | `internal/bootstrap/` |

## The entity tree

Every object on this page is a row of the `entity` table, with a specialization table for the types that need more columns (`space`, `post`, `document`, `template`, `innovation_pack`, `innovation_hub`). The tree itself, handles, the allowed-parent table and how walks end are described in [Data model](data-model.md#the-entity-tree). The hierarchy rows that matter here:

| Parent | Child | Meaning |
|---|---|---|
| `platform` | `space` | A top-level space |
| `space` | `space` (`max_depth` 2) | A subspace; at most two space levels below a top-level space |
| `tombstones` | `space` | A deleted space (see [Deletion](#deletion)) |
| `space` | `post` | A post on the space's page |
| `post` | `post` (`max_depth` 1) | A response to a post; a response cannot have responses |
| `post` | `document` | The post's content document, or the starting document for its responses (`document.role` `content` or `response_default`) |
| `space`, `post`, `document` | `room` | The space's updates room, a post's comments room |
| `platform`, `space`, `innovation_pack` | `template` | A template in that scope's library |
| `template` | `space`, `post`, `document` | A template's body |
| `account` | `innovation_pack`, `innovation_hub` | A catalogue hosted by an account |
| `platform` | `forum` | The one forum |
| `forum` | `forum_category` | A forum category |
| `forum_category` | `post` | A forum discussion |
| `virtual_contributor` | `knowledge_base` | A virtual contributor's own knowledge base |
| `knowledge_base` | `post` | A knowledge post |

Code derives a space's level from the tree (the count of consecutive space ancestors) and reads the bound from the row's `max_depth`, so the level limit is not hard-coded elsewhere. Pack and hub handles are unique platform-wide per type, beyond the per-parent uniqueness of every handle.

## Spaces and subspaces

A space is an `entity` of type `space` plus a `space` row:

| Column | Meaning |
|---|---|
| `account_id` | The hosting account. Required on a top-level space, forbidden deeper |
| `current_stage_id` | The space's current stage (a `choice` row) |
| `sort_order`, `pinned` | Position among sibling subspaces |
| `origin_template_id`, `origin_captured_at` | The template the space was created from |
| `settings` | Content settings (JSON) |

There is no space "kind" column. Knowledge bases, innovation packs, innovation hubs and the forum are entity types of their own. The GraphQL `Space` type has a `kind` field (enum `SpaceKind`).

`Space.lastActivityAt` is the time of the newest event in the space itself (not its subspaces) that its activity feed shows the reader, at any age, or null when there is none (`internal/adapter/postgres/queries/activity_read.sql`). The feed is described in [Activity](events-notifications-search.md#activity).

### Status

A top-level space has a status: `active`, `demo`, `archived` or `inactive`. It is stored as an `entity_fact` row (fact `visibility`). A new top-level space starts `active`, or `inactive` when `createSpace` is given `status: INACTIVE`, which anyone allowed to create the space may choose; an inactive space takes a hosted-space slot on its account like any other. After creation the status changes only through declared lifecycle transitions (`lifecycle_transition` rows of kind `space`): `archive`, `deactivate`, `demo`, `restore`, `activate`. Every transition requires `ACCOUNT_LICENSE_MANAGE`. The mutation is `setSpaceStatus(id, event)`; it accepts top-level spaces only, a subspace reads its root's status, and each change writes an audit entry (`internal/app/space_write.go`).

### Settings and facts

`Space.settings` is served as one flat JSON object, but stored in two places (`internal/app/space_update.go`):

- Settings that authorization rules read are `entity_fact` rows. The space facts declared in `db/seed/attributes/fact_type.tsv` are `allow_callouts`, `allow_subspaces`, `allow_guests`, `allow_platform_support_as_admin`, `inherit_membership`, `membership_policy`, `subspace_invites`, `parent_rights_policy`, `visibility` and `promote`. `Space.settings` carries the first seven; the other three have their own mutations: `setSpaceAudience`, `setSpaceStatus` and `setPromotion`.
- Everything else is the `core.space_settings` attribute. Its JSON schema declares `sort_mode` (`custom` or `alphabetical`), `permissions`, `subspace_sidebar` (the first phase sidebar shown on the subspace page), `events_from_subspaces`, `user_information_visibility`, `form`, `limits` and the system-owned `video_call_room_id`. `updateSpace` refuses a write to a system-owned key.

`updateSpace` edits the profile, handle, tags, guidelines, settings and application form under `UPDATE`. A handle change also needs the type's declared rename privilege (`UPDATE_NAMEID` for spaces), and each attribute needs its own declared write privilege. A Subspace handle must have 3 to 28 characters when supplied on creation or changed on update. A new handle that another space under the same parent already holds fails with the code `HANDLE_TAKEN` and the message `handle is taken`, as on creation, through `updateSpace` and `updateActor` alike. `setSpaceAudience` writes the `parent_rights_policy` fact under `UPDATE`; read verdicts follow from that one fact.

Subspaces are ordered with `reorderSubspaces` and `pinSubspace`, both gated by `UPDATE` on the parent. `Space.subspaces(first)` (default 60, at most 200) lists a space's direct child spaces to a reader with `READ` on it: pinned children first, then by sort order, then by name ignoring case, as legacy did. Each child is shown only if the reader may see it, and a nested `subspaces` reads one more level. Reordering renumbers the listed children in steps of ten and writes only the rows that change.

## About: profile, facets, tags and links

Descriptive data is shared by every entity type that has a profile (`entity_type_config.requires_profile`); it is not space-specific.

| Part | Storage | Notes |
|---|---|---|
| Profile | `profile` | `display_name` (1 to 128 characters), `tagline`, `description` (markdown), `location` (JSON) |
| Facets | `entity_attribute` | One JSON value per declared `attribute_type`; validated by the type's `value_schema` |
| Tags and other vocabularies | `choice_set`, `choice`, `label` | A label attaches a choice to an entity |
| Links | `link` | References, with a declared role (`core.link_role`) and an optional file |
| Entity references | `entity_reference` | Entity-to-entity relations with a declared role (`host`, `item`, `trusted_org`, `addressee`) |

The `attribute_type` table is the registry of everything that can be attached: its namespace and name, kind, the entity types it applies to, its JSON schema, the privilege needed to read it and, in `options`, the privilege needed to write it and whether it is copied when the entity is copied (`clone`).

Facets declared for spaces:

| Attribute | Kind | Content |
|---|---|---|
| `core.purpose` | section | `{why, who}`; readable with `READ_META`, written with `UPDATE` |
| `core.guidelines` | section | Community guidelines; also the body of a GUIDELINES template |
| `core.application_form` | section | The questions asked of applicants |
| `core.space_settings` | setting | See above |
| `core.classification` | choice set | Classifications; see below |
| `core.tags` | choice set | Open vocabulary; equality is trim, whitespace collapse, NFC and case folding, and the first entered spelling is displayed |

In GraphQL, `About` serves `displayName`, `tagline`, `description`, `location` and `facets(namespace, names)`. `UpdateAboutInput` carries the same profile fields and a list of `{namespace, name, value}` facet writes; only declared facets are accepted.

A classification is a `core.classification` choice set owned by a space, with ordered values and a selection. It is added from a CLASSIFICATION template with `addClassification(space, template, label)`, edited with `updateClassification` (label, settings, selected values) and removed with `removeClassification` (`internal/app/template_write.go`). The label's normalized form is the owner-local key, so two classifications of one space cannot share a label.

## Stages

A stage is the unit that divides a page: a tab of a top-level space, a phase of a subspace's innovation flow, or a column of a task board. All three are the same structure: a `choice` row in a `core.stage` choice set owned by the space or by the task-board post. `post.stage_id` places a post in a stage.

| Aspect | Space | Task board post |
|---|---|---|
| Owner of the stage set | The space | The post (`content_kind = 'task_board'`) |
| Maximum stages | 8 | 20 |
| Protected first stages | 0 | 1 |
| Privilege to edit | `UPDATE_INNOVATION_FLOW` on the space | `UPDATE` on the post |

The bounds come from `stage_settings` in the type's options (`db/seed/types/entity_type_config.tsv`) and can be overridden per set in `choice_set.settings` (`min`, `max`, `protected_first`). A set that already exceeds its maximum stays editable and can shrink.

Each stage has a name (unique within its set), a description, a sort order and settings validated by the `core.stage` schema: `visible`, `description_display_mode`, `show_publish_details`, `sidebar`, `allow_new_posts`, `layout`, `is_done`, `wip_limit`, `labels` and the system-owned `protected` flag. A stage with `allow_new_posts: false` refuses new posts. Every phase stores its own ordered `sidebar` list. A new phase in a space receives the generic list when the request omits it. The subspace page reads the first phase’s list through `Space.settings.subspace_sidebar`; the space stores no copy of it, and the read serves the first phase’s list. Updating a later phase leaves that field and the earlier lists alone. An `updateSpace` edit to `subspace_sidebar` also updates the first phase.

Mutations (`internal/app/stage_write.go`): `upsertStage`, `deleteStage`, `reorderStages`, `setCurrentStage`. Deleting a stage first moves its posts to the first remaining stage. When the first phase of a subspace is deleted, the new first phase inherits its sidebar. On reorder, subspace sidebars stay at their positions while the phases move. Top-level spaces and their templates keep sidebars attached to phase identity. A protected stage cannot be deleted. A stage may also carry a default post template (see Template defaults).

On update, omitted stage settings retain their stored values. An explicit JSON null removes a supplied setting. Removing the first subspace phase’s `sidebar` clears `Space.settings.subspace_sidebar` in the same transaction. An empty array stores an empty list.

On upgrade, an existing subspace sidebar is copied to every phase of that subspace, including subspace template bodies. Existing top-level phase lists are preserved.

## Posts

A post is the one recursive content node. A top-level post (called a callout in parts of the code) is a child of a space, knowledge base, forum category or template. A response (a contribution) is a child of a post. The `post` row holds:

| Column | Meaning |
|---|---|
| `content_kind` | What the post itself is |
| `allowed_response_types` | Ordered ordinary contribution choices. An empty list closes ordinary admission. |
| `response_policy` | `who` (`members` or `admins`), `accept_new`, `comments_on_responses`, `max_per_contributor`, `allowed_document_types` |
| `response_defaults` | Inline starting content for new responses |
| `stage_id`, `sort_order` | Placement |
| `published_at`, `published_by` | Set once published |
| `starts_at`/`ends_at`, `starts_on`/`ends_on`, `timezone`, `location`, `roll_up` | Event schedule: exactly one of a timed pair or an all-day date pair |
| `due_at` | Task deadline |
| `settings` | Kind-specific settings |
| `origin_template_id`, `origin_captured_at` | The template the post was created from |

### Post kinds

Kinds are rows of `post_kind` (`db/seed/types/post_kind.tsv`). `role` says whether a kind may be a post's own content, a response, or both.

| Kind | Role | Content lives in | Notes |
|---|---|---|---|
| `text` | both | Profile description | Plain post or text response |
| `document` | both | A child `document` | Whiteboard, memo or office document; live collaboration |
| `link` | response | `link` row, role `item` | Link collection item |
| `cta` | content | `link` row, role `cta` | Call to action |
| `gallery` | content | `gallery_item` rows | Ordered images |
| `poll` | content | `core.poll_option` choice set; votes are per-actor labels | Question and settings in the choice set's settings |
| `event` | content | Schedule columns | Calendar event; takes no stage |
| `contributors` | content | Computed at read time | Blueprint holds display settings only |
| `spaces` | content | Computed at read time | Blueprint holds display settings only |
| `form` | content | Question set | Private `form_response` submissions default to one per contributor. Ordinary contributions can be configured independently. |
| `form_response` | response | `core.form_answers` section | Not templatable; has no comments room |
| `task_board` | content | Its own stage set (columns) and the authored framing | Native boards default to `task`. Portable board definitions can select `post` for text cards. |
| `task` | response | Columns `due_at`, assignee labels | Only under a task board; always in a column |

Kind-specific behaviour lives only in `internal/kind/`: each kind registers a `PostHandler` (`Validate`, `BeforeCreate`, `SideEffects`, `Export`, `Upgrade`, `Resolve`), and kinds without one use the default handler. The app layer looks the handler up by kind; a few creation rules (event placement, forms in knowledge bases, task columns, form submissions) still test the kind in `internal/app/content_create.go`. Kind metadata is also served to clients through `Config.postKinds`, including each kind's blueprint and settings schemas.

A readable post's reaction totals are available separately from the reactor identities, which require platform `READ_USERS`. A poll names its voters under the same privilege, and only where its results show them: `results_detail` is `full` and `results_visibility` lets the reader see results.

### Reading posts and contributions

`Post.allowedResponseTypes` returns the ordered choices. `Post.responseKind` remains the
legacy family projection. It returns `form_response` for a standalone form, the card family
for a board, and null for a mixed family or an empty ordinary list. `spacePosts(responseKinds: ...)`
matches any admitted family, including `form_response` for a form or form-framed board.
Other filters intersect with this match.

`Post.responses` and `Post.responseCount` accept an optional `channel` of `ORDINARY` or
`SUBMISSIONS`. Omit it or pass null to select submissions for a standalone form and ordinary
contributions for other posts, including form-framed boards. Each channel has its own authorized
count and cursor. The default channel accepts its existing cursors. The connection defaults to
three results when `first` is omitted or null. Use explicit page sizes for larger previews and
continue with `pageInfo.endCursor`.

Select `TaskBoardContent.tasks` to read every authorized card in ascending `sortOrder`, then ID.
The card's `stage.id` identifies its column. Select `framingKind` and `framing` for the board's
introductory content through the existing typed union. Text has a null payload. A document needs
its own READ before its payload is returned. The board's form submissions are available through
the submissions channel. `myTasks` continues to list assigned open native tasks by due date.

With **Follow space visibility**, a reader with READ on a Contributors post in a public
space can see each contributor whose actor profile admits READ_META. Counts include those
same actors. With **Members only**, a signed-out visitor, guest or signed-in nonmember
sees zero member users and no member-user cards. Organizations and virtual contributors
remain visible and contribute to their respective counts when their actor profile admits
READ_META. Members can also see admitted member users and their count. Poll voter and
reaction identities require `READ_USERS` under their existing rules.

### Creating a post

`createPost` takes a `CreatePostInput` (`parent`, `stage`, `handle`, `blueprint`, `template`, `publish`, `notify`) and returns a `BlueprintResult` (`internal/app/content_create.go`). The blueprint is a versioned JSON envelope with one root node of type `post`; it is the same format a template uses to transport a post.

Which privilege is needed on the parent is declared per child kind in the post type's creation rules:

| Child | Parent | Privilege on the parent |
|---|---|---|
| `event`, `form` | space | `CREATE` |
| any other kind | space, knowledge base | `CREATE_CALLOUT` |
| any kind | post (a response) | `CONTRIBUTE` |
| any kind | forum category, template | `CREATE` |

A parent the caller cannot read answers as not found. A readable parent without the privilege
answers as forbidden. An ordinary response must match a type and any document subtype restrictions
admitted by the parent's policy. Creation also checks `accept_new`, `who: admins` (requires the
parent's UPDATE), and the contributor's current count against `max_per_contributor` or the kind's
default. A private form submission uses its own admission policy and count.

Create a board with `data.content_kind: "task_board"` and the selected `data.board_framing` in the
blueprint. A form-framed board uses the same CREATE gate and eligible space placement as a form.
Set `data.allowed_response_types` to the ordered choices. Old singleton blueprint inputs still
decode. On a reusable definition, `updatePost` accepts `content.board_framing` and
`responsePolicy.allowed_response_types` when the corresponding field is supplied. Omitted
fields retain their stored values. Live posts retain their selected framing and contribution types
when editing the body or closing a channel. On a form, ordinary settings and inline defaults live
in `response_policy.ordinary` and `response_defaults.ordinary`. The form fields retain their existing paths.

Response creation checks the count and inserts in one statement. Concurrent statements can still both see unfilled capacity before either commits.

A new post is placed first in its stage. A post in a space takes the selected stage or the first one, except an event. A comments room is created when the kind declares one. With `publish: false` the post starts as a draft.

### Status

Post status is `draft`, `published` or `archived`, moved by `setPostStatus(id, event)` with the events `publish`, `unpublish`, `archive` and `restore`, each requiring `UPDATE` on the post. Publishing enqueues a `post.published.v1` outbox event in the same transaction (`internal/app/post_lifecycle.go`).

### Other post operations

| Mutation | Effect |
|---|---|
| `updatePost` | Profile, tags, settings, content, response policy and defaults, comments switch |
| `movePost(id, parent, stage)` | Move to another stage or parent inside the post's own container. A top-level post moved to another space is a transfer: it needs `TRANSFER_RESOURCE_OFFER` and `TRANSFER_RESOURCE_ACCEPT` on the platform and `READ` on both spaces, and forms, including form-framed boards, cannot be transferred (`internal/app/post_write.go`) |
| `reorderPosts` | Manual order within a parent |
| `deletePost` | Retire the post and everything under it (see Deletion) |
| `setEvent` | Edit an event's schedule |
| `setPostPublisher(id, publishedBy, publishedAt)` | Set who published a post and when. Requires `UPDATE_CALLOUT_PUBLISHER` on the post; `publishedBy` must be a user; an omitted argument leaves its column unchanged. Writes a `platform_resource` audit entry (`internal/app/post_update.go`) |
| `react`, `vote`, `addPollOption`, `updatePollOptions`, `setPollStatus` | Reactions and polls |

### Forms

A `form` post holds an ordered question set. On create and update, the form title may have up to 512 characters and the description up to 2048. Both are stored trimmed, and blank values are omitted. Its response policy carries who may read submissions: `all`, `admins` or `own`. That audience is stored as the `response_readers` fact (`member`, `admin`, or absent for own) rather than in `response_policy`, so that read rules can use it.

A submission is a `form_response` post under the form. It is accepted only while the form is published, and the submitter must acknowledge the audience (`members` or `admins`) that will see the answers (`internal/app/content_create.go`). The handler replaces the submitted answers with a snapshot that includes each question's prompt and type and the selected option labels, so later edits of the form do not change what was submitted (`internal/kind/form_submission.go`). Answer length limits (512 UTF-16 units for short text, 2048 for long text) are declared in the kind's options. A form cannot be created in a knowledge base.

## Forum

There is exactly one `forum` entity, under the platform (a unique index enforces it). Its children are `forum_category` entities, and a discussion is a post under a category with its own comments room. A discussion's title and handle are unique across the whole forum, not just its category; the application checks this at creation and accepts the race of two concurrent creations (`internal/app/content_create.go`). `Forum` and `ForumCategory` are `Node` types read through `node` and `resolve` (`internal/adapter/graphql/schema/forums.graphql`).

A category's archived state is the `archived` fact on the category (default false). `Forum.categories` leaves archived categories out; `ForumCategory.archived` answers it when the category is read by id. No mutation archives or restores a category.

## Catalogues: innovation packs and hubs

Packs and hubs are entity types parented on their hosting account, so the tree itself records who hosts them and a transfer is a move.

| | Innovation pack | Innovation hub |
|---|---|---|
| Purpose | A library of templates | A curated landing page on its own subdomain |
| Children | `template` | None |
| Extra columns | `listed`, `discovery_scope` | `subdomain` (unique), `listed`, `discovery_scope` |
| Creation privilege on the account | `CREATE_INNOVATION_PACK` | `CREATE_INNOVATION_HUB` |
| Entitlement | `account-innovation-pack` | `account-innovation-hub` |

`listed` and `discovery_scope` (`public`, `own_organization`, `direct_link`) describe discovery only; they do not grant or remove `READ`. GraphQL serves the scope as `searchVisibility` (`PUBLIC`, `ACCOUNT`, `HIDDEN`). New catalogues default to listed with scope `own_organization`.

A hub selects what it shows in one of two modes, stored as the `core.innovation_hub_settings` attribute (GraphQL `HubSelectionMode`): `LIST`, where the curated items are ordered `entity_reference` rows with role `item` (spaces, packs or virtual contributors), or `VISIBILITY`, with a non-empty space status filter.

`createCatalogue`, `updateCatalogue` and `deleteCatalogue` are served by `internal/app/account_catalogues.go`. Creation checks the declared privilege first and then the account's capacity; a holder of `ACCOUNT_LICENSE_MANAGE` on the account may exceed capacity. The `library` query lists templates, packs or hubs. Packs and hubs are the listed ones with a public discovery scope that the caller may read, promoted first and then newest first; for a holder of the type's admin list privilege on the platform it lists every one, newest first (`internal/adapter/postgres/queries/library_catalogue.sql`). Templates are listed newest first.

## Templates

### Storage

A template is an entity of type `template` plus a `template` row (`kind`, `source_entity_id`, `settings`, `captured_at`). There is no serialized body: a template's content is ordinary rows beneath it.

| Kind (`template_kind`) | Body |
|---|---|
| `space` | One child `space`, with its stages, posts, documents and subspaces |
| `post` | One child `post`, of any content kind |
| `document` | One child `document` |
| `guidelines` | The `core.guidelines` section on the template itself |
| `response_default` | The `core.response_default` section on the template itself |
| `classification` | A `core.classification` choice set owned by the template |

A template may only be a child of the platform, a top-level space or an innovation pack, and has at most one body child, whose type must match its kind. These rules are triggers in `db/schema.sql`.

Because the body is real rows, the same editors and intents work on it as on live content. What keeps it from behaving like live content is its position:

- `entity.authoring_scope_id` is set by trigger to the template's id for the template and everything under it, and is null for live rows. Clients cannot write it.
- Only types with `allowed_in_template` (space, post, document) may exist under a template. A body space has no account, body rows carry no credentials, and a body post gets no comments room and no draft status.
- A row cannot be moved across the boundary between live and template content; the transition is always a copy.
- Search indexing and the candidate scans behind space lists skip rows whose `authoring_scope_id` is set.

A template is ready when its body root exists and its required documents have their first content (`template_ready` in `db/schema.sql`). A space template can copy a post's whiteboard or memo slot as an empty document when that slot has no saved content. `Template.ready` serves this, and using an unready template fails with `TEMPLATE_NOT_READY`.

### Creating and editing

`createTemplate(scope, kind, source | blueprint | init, about, settings, handle)` needs the template type's creation privilege on the scope (`CREATE`). Exactly one of `source`, `blueprint` and `init` supplies the body. `settings` sets the template's settings; a `SPACE` template requires `settings.level`, which a captured source supplies from its depth.

- With `source`, it captures live content: a space or subspace into a `SPACE` template (`recursive` controls whether subspaces are included), or a post into a `POST` template. A `source` may also be a ready template, which is copied under `READ` on it (`internal/adapter/postgres/queries/template_write.sql`). For live content the gate is evaluated in one call: `UPDATE` on the source, `CREATE` on the scope, a live (non-template) source, and the source space's `space-flag-save-as-template` entitlement. The same rule is served as `can.saveAsTemplate` on `Space` and `Post`.
- With `blueprint`, it writes the body from a blueprint envelope whose root node has the template's body type, without a live source (`internal/app/template_blueprint.go`). The files the blueprint binds must be readable by the caller and are copied into the template's own storage; the contents of collaborative documents are staged as copies before the write (`internal/app/template_artifact.go`).
- With `init`, it creates a section template (`GUIDELINES`, `RESPONSE_DEFAULT`) from one section value with links, a choice-set template (`CLASSIFICATION`) from 1 to 50 values with unique keys and names, or — with `init.document` — a template whose body is one new standalone document, created blank, from a document blueprint, from a source document or from a file.

Capture (`internal/app/template_capture.go`) reads the source in one `REPEATABLE READ` snapshot, stages the documents' content, then writes the template in a second transaction that re-checks the gate and confirms the source's structure is unchanged; otherwise it answers `CONFLICT` and writes nothing. Read access is evaluated per node: a subspace or post the caller cannot read is left out and reported in `BlueprintResult.omissions` (`SUBSPACE_UNAVAILABLE`, `POST_UNAVAILABLE`) by its position in the capture, never by id. A document or file the caller cannot read fails the capture. Files are copied into the template's own storage, so a template survives the deletion of its source.

`updateTemplate` edits catalog metadata and, for section and choice-set kinds, the body value. Given a `blueprint`, it replaces the template's body with that blueprint; given a `source`, it captures the body again from that live source, under `UPDATE` on the template and on the source; at most one of `source`, `blueprint` and `init` may be supplied. Body rows of structural kinds are edited with the ordinary post, space and document mutations.

### Using a template

Every use makes an independent copy; nothing links an instance back to its template except the `origin_template_id` and `origin_captured_at` history columns.

Copied polls start open. A copied standalone form or form-framed board opens private submissions. The ordinary admission list, enabled state, policy and defaults carry through from the definition. Template definitions refuse additions. Copies mint fresh form question IDs and start with no votes, cards or answers. The copy includes a starting whiteboard when the destination admits whiteboard responses. An incompatible default stays on the source post.

| Use | Entry point | Requirements |
|---|---|---|
| New space | `createSpace(template)` | See Space creation |
| New post | `createPost(template)` | `READ` on the template, kind `post`, ready, plus the post's own creation rule |
| Apply to an existing space | `applyTemplate(target, template, mode)` | `READ` on the template, `UPDATE` on the target |
| Add a classification | `addClassification` | See About |

When a template is given, the supplied blueprint is an overlay, not a second source. It may set the root's profile (name, tagline, description) and tags. Any other supplied field must be omitted, empty or equal to the template's value; a differing value is a validation error naming the field (`internal/app/template_overlay_field.go`).

`applyTemplate` on a `SPACE` template has four modes (`internal/app/template_apply.go`), all in one transaction:

| Mode | Existing posts | Stages | Template posts |
|---|---|---|---|
| `flow` | Kept | Reconciled | Not copied |
| `add` | Kept | Reconciled | Copied |
| `replace` | Retired | Reconciled | Copied |
| `delete` | Retired | Reconciled | Not copied |

Stage reconciliation matches template stages to existing ones by trimmed, case-folded name. A matched stage keeps its id and posts and takes the template's description and settings; an unmatched template stage is inserted; an existing stage with no match is removed and its posts move to the first stage. Protected stages are never removed and keep their own description and settings apart from the sidebar. The result must respect the stage maximum. Applying a `GUIDELINES` template replaces the space's guidelines section (mode `replace` only).

### Template defaults

Default bindings are data. `template_slot` declares the slots:

| Slot | Owner | Level | Used for |
|---|---|---|---|
| `space_l0` | platform | 0 | New top-level spaces |
| `subspace` | platform | any | New subspaces |
| `subspace_default` | a top-level space | any | That space's subspaces; inherits `subspace` when unset |
| `tutorials` | platform | any | Tutorial posts appended to a new space |
| `vc_knowledge` | platform | any | Default knowledge content of a virtual contributor |

`template_default` holds one row per `(owner, slot)`, and `stage_template_default` binds a `POST` template to a stage. `setTemplateDefault(scope, slot, stage, template)` binds or clears a slot under `UPDATE` on the owner; `stage` is given exactly when `slot` is `stage`, and the stage must belong to the owner; the caller must be able to read the template, and its kind and level must match the slot, otherwise the call fails with `DEFAULT_UNAVAILABLE` naming the slot. `templateDefaults(scope)` reads the bindings; a template the caller cannot read is served as no template.

At every start, `internal/bootstrap/` creates a template for each platform slot that has no binding, from the definitions embedded in `internal/bootstrap/templates.json`, and creates the `platform-classifications` pack with its `sdgs` classification template when absent. A slot that already has a template is left untouched; a slot cleared to no template is filled again at the next start.

## Space creation

`createSpace`, with a `CreateSpaceInput` (`parent`, `account`, `plan`, `status`, `handle`, `blueprint`, `template`, `tutorials`), creates both top-level spaces and subspaces (`internal/app/space_create.go`, `internal/app/create_space_template.go`).

1. Exactly one of `account` (top-level) and `parent` (subspace) is given. `plan` and `status` are allowed only with `account`, and `status` only as `ACTIVE` or `INACTIVE`. An anonymous caller is refused.
2. The blueprint has exactly one root node of type `space` with a profile and no handle. Tagline is at most 128 characters and description at most 65568. The `files`, `assets` and `artifacts` carriers must be absent or empty.
3. The source template is `input.template`, or the slot default: `space_l0` for a top-level space, the root space's `subspace_default` for a subspace, else the platform's `subspace` slot. A space is always created from a template. A missing or unready default fails with `DEFAULT_UNAVAILABLE`.
4. The gate is the space type's creation rule: `CREATE_SPACE` on the account, or `CREATE_SUBSPACE` on the parent space. The parent must be a live space within the level limit. A caller-chosen template needs the caller's `READ`; a slot default is used without it.
5. For a top-level space a license plan is chosen from the account's available space plans: the given one, or the first available.
6. The template's tree is copied under the parent: each space with its facts, settings, stages, current stage, posts, documents, tags, links and references, and an updates room. The supplied profile and tags overlay the root. A top-level space starts with status `active`, or `inactive` when so requested (see [Status](#status)).

Not everything in a template is always copied, and what is left out is listed in `BlueprintResult.omissions`:

| Code | Cause |
|---|---|
| `DEPTH_EXCEEDED` | A template subspace would exceed the level limit; it and its subtree are skipped |
| `REFERENCE_UNAVAILABLE` | A reference to an entity outside the template that the caller cannot read, or of a type the role does not allow |

Roles are granted in the same transaction. The creator receives the space type's declared creator roles (`member`, `lead`, `admin`) on every space of a top-level create, and on a new subspace's root when the creator is a member of the parent. When the hosting account of a new top-level space belongs to an organization, that organization receives `member` and `lead`. A new subspace is placed before its existing siblings.

With `tutorials: true`, the posts of the template bound to the platform `tutorials` slot are appended to the new space, each in the stage with the same name or else the first stage. The call fails if no tutorial content is bound.

The whole creation is one transaction, including the outbox events it emits.

A `handle` that another space under the same parent already holds fails with the code `HANDLE_TAKEN` and the message `handle is taken`, for a top-level space and a subspace alike. The unique index on `(entity_type, parent_id, handle)` decides it, so two concurrent creations cannot both succeed. Other conflicts keep the code `CONFLICT`.

## Moving, transferring and converting

| Mutation | What changes | Gate |
|---|---|---|
| `moveSpace(id, parent, account, autoInvite, message)` | The space's parent | `TRANSFER_RESOURCE_OFFER` on the platform |
| `transfer(id, account)` | The hosting account of a top-level space, pack, hub or virtual contributor | `TRANSFER_RESOURCE_OFFER` on the source account and `TRANSFER_RESOURCE_ACCEPT` on the destination |
| `convertAgentKnowledge(agent)` | Where a virtual contributor's knowledge lives | `TRANSFER_RESOURCE_OFFER` on the platform |

`moveSpace` (`internal/app/space_move.go`) moves an existing subspace. Moving under another space changes its parent. Moving under the platform promotes it to a top-level space, on the given account or on the account of its former root, with a license plan assigned and its former root's status; `account` is refused for any other move. A promoted space keeps its handle unless a top-level space already holds it or it is reserved at the top level; it then gets the first free numbered handle, such as `climate-1`. The move is refused if it would create a cycle, change nothing, or push the space or its subtree past the level limit. When the level or the root changes, pending membership requests of the moved space are closed. When the space moves to another root, role credentials on it and its descendants are revoked, and with `autoInvite` the former holders who are members of the destination root are invited to the moved space. When it moves deeper under the same root, role credentials on it are revoked except those of its admins. A promotion revokes no roles. An invitation message longer than 500 characters returns `VALIDATION` and leaves the space where it was. The move is audited and search is told to re-read the subtree.

`transfer` requires capacity on the destination account, unless the caller holds `ACCOUNT_LICENSE_MANAGE` there. For a space it rewrites `account_id` and the `host` reference; for the other types it re-parents the entity.

`convertAgentKnowledge` (`internal/app/space_move_knowledge.go`) converts a virtual contributor whose knowledge is a space into one that uses its own `knowledge_base` entity: the space's posts and their document files are moved under the knowledge base, and the agent's selected knowledge source is switched in the same transaction. A space that contains a form post cannot be converted.

## Deletion

Deleting a post, document, template, pack or hub does not remove its `entity` row. The row's type becomes `tombstone` and its handle is cleared, so the id, parent and attribution remain for history, audit and references. The files, links and choice sets of the retired content are removed (`internal/app/post_write.go`, `internal/adapter/postgres/queries/post_write.sql`).

Retirement works on a subtree: it collects the root and every descendant, then retires documents first and the remaining nodes after. The node types it accepts are post, room, space, template, innovation pack, innovation hub and, for the internal path that scrubs a virtual contributor, knowledge base, which is how a template's body or a pack's templates go with their owner.

| Mutation | Gate | Notes |
|---|---|---|
| `deletePost` | `DELETE` on the post | A form response by another author is instead gated by `CREATE` on the containing space |
| `deleteDocument` | `DELETE` on the document | |
| `deleteTemplate` | `DELETE` on the template, no blockers | Clears every default binding to the template first, with an audit entry and a `template.defaults_cleared.v1` event per affected scope |
| `deleteCatalogue` | `DELETE` on the pack or hub, no blockers | A pack's templates are retired with it, after their default bindings are cleared as for `deleteTemplate` |

`deleteSpace` (`internal/app/space_delete.go`) works differently, because a space is more than content. It applies to a space that is not template-authoring content, needs `DELETE` on the space, and is refused with a conflict while the space has child spaces (`CHILD_SPACES`) or is the knowledge source of an active virtual contributor the caller may not delete (`KNOWLEDGE_USERS`). In one transaction it:

- parks the active virtual contributors that use the space as their knowledge source, as `KEPT`; a disabled contributor is not counted as a user of the space and keeps its reference (see [Deactivation and deletion](actors-and-membership.md#deactivation-and-deletion));
- clears every default binding that points at a template the space owns, with an audit entry and a `template.defaults_cleared.v1` event per affected template and scope; the templates themselves stay in the subtree;
- moves the space, with its whole subtree, under the `tombstones` umbrella, clears its handle, takes it off its account, and deletes every credential held by or on the subtree (the space is also an actor, so a membership it holds elsewhere goes too);
- closes the subtree's open membership requests with their facts;
- writes an `entity_tombstoned` audit entry with the former parent and account as the delete read them, and queues a refresh of the search index for the subtree, which the index follows asynchronously.

Nothing is deleted: posts, documents and files stay in place with their ids. No mutation restores a deleted space yet; the audit entry keeps what moving it back needs. The authorization rules name the umbrella nowhere, so nobody reads anything under it, and no listing carries the space. For now a file's uploader still reads their own file there. A subspace that exists when the delete reads the subtree makes it fail with a conflict instead of leaving with its parent. The delete takes no lock, so a subspace or a move that commits after that read is not detected; if a move commits in that window, the audit entry names the parent the delete read. `moveSpace` refuses a deleted space and a target inside one, because neither has an account.

`deletePreflight(id)` answers whether a delete is allowed and what blocks it (`internal/app/delete_preflight.go`). Blocker kinds are data (`db/seed/types/delete_blocker_kind.tsv`): `CHILD_SPACES` (a space that still contains child spaces), `HOSTED` (an owner that still hosts spaces, virtual contributors, packs or hubs), `LAST_HOLDER` and `KNOWLEDGE_USERS` (a virtual contributor that uses the space as its knowledge source; it blocks only while the caller cannot delete one of them, since the delete parks the rest). The response gives a count per kind and a sample of up to 25 blocking nodes, each with whether the caller can resolve it. The same decision is run again inside the write transaction of the delete, so a blocker present when the delete runs refuses it whatever the preview said; the window described above, a subspace or move committed after the delete reads the subtree, remains.

A membership request is not removed by a generic delete: it ends through its lifecycle's `CANCEL` edge, which exists only in some states (`db/seed/attributes/lifecycle_transition.tsv`). For a request, `deletePreflight` answers `allowed: true` exactly while that edge is available, under the privilege the edge declares (`DELETE` today), the same check `respondToRequest(CANCEL)` makes. An accepted, rejected or archived invitation answers `allowed: false`, though its organization's admin holds the raw `DELETE` privilege, which `GenericNode.privileges` keeps listing.

## Reading through GraphQL

### Read tiers

Two privileges decide what a reader sees of a node (`internal/app/boot.go`):

- `READ` serves the node in full.
- `READ_META` serves its "face": the fields the type declares as metadata (`read_meta_fields` in `db/seed/types/entity_type_config.tsv`), such as a space's about.

A caller with neither gets the same answer as for an id that does not exist. Individual fields can also declare their own privilege (`read_field_privileges`). A field the caller's tier does not allow is served as null rather than failing the request. Each type's `can` object (`SpaceCan`, `PostCan`, `TemplateCan`, ...) serves the caller's verdicts for the actions on that node, so clients do not derive permissions from roles.

### Root queries

| Query | Purpose |
|---|---|
| `node(id)` | One node by id |
| `resolve(url)` | A URL path to its node, with `state` (`OK`, `NOT_FOUND`, `FORBIDDEN`), the readable ancestors and the closest readable node |
| `subtree(root, maxDepth, includeRoot, types, kinds, kindTypes, stopAt, first, after)` | Every node under a root the caller is authorized to see, to a depth |
| `walk(root, types, maxDepth, first, after)` | A typed walk below a root |
| `spaces(filter, order, first, after)` | Space lists: top level, children of a parent, by account, by membership, most active. `order` is `PROMOTED_OLDEST` (promoted first, then oldest) or `NEWEST` |
| `spacePosts`, `spaceEvents`, `post(id)`, `spaceTags` | Post lists, calendar events, one post, tag counts |
| `myTasks(first, after)` | The open tasks assigned to the caller that the caller can read, across all task boards: earliest due date first, undated tasks last. A task in a column marked done is left out (`internal/app/task_mine.go`) |
| `templates(scope, kind)`, `templateDefaults(scope)`, `library(filter, first, after)` | Template and catalogue lists; `templates` is not paginated |
| `readMeta(ids)` | The about of up to 500 nodes by id |

URL paths are composed from handles by declared route rules (the `entity_route_declarations` view in `db/schema.sql`): a subspace at level 1 is under `challenges/`, deeper levels under `opportunities/`, posts under `collaboration/` (events under `calendar/`), responses under `posts/`, and forum discussions under `discussion/`.

### Authorized subtree reads

`subtree` exists so that a page can load a whole space in a small, fixed number of requests instead of one per item (`internal/app/subtree.go`). One SQL statement walks the tree below the root in pre-order, evaluates authorization for each row, and returns only rows the caller may see, with the fields the GraphQL selection asked for. `types` and `kinds` select which nodes are returned, `stopAt` stops descent at given types, and `maxDepth` bounds depth. A root that is hidden or unknown yields null.

### Connections

List fields use Relay-style connections: `edges { node, cursor }`, `pageInfo { hasNextPage, hasPreviousPage, startCursor, endCursor }` and an optional `totalCount`. The connection types (`SpaceConnection`, `PostConnection`, `TemplateConnection`, `NodeConnection` and others) are generated into `connections.gen.graphql` from `cmd/tools/gen-connections/manifest.txt`.

- Pages are keyset pages: the cursor names the last row returned, and the next page starts after it in the list's order. Each read asks for `first + 1` rows; the extra row only sets `hasNextPage` and is never returned. `hasPreviousPage` is true when `after` was given.
- `first` is bounded per list, and a value outside the bound is refused as invalid, not clamped:

  | List | Default | At most |
  |---|---|---|
  | `subtree`, `walk`, `spaces`, `spaceEvents` | 500 | 500 (`SpacesPageSize` in `internal/app/boot_spaces.go`, `SpaceEventsLimit`) |
  | `library` of packs or hubs | 20 | 500 |
  | `library` of templates, `spacePosts`, `myTasks` | 20 | 100 |
  | `Post.responses` | 3 | 100 |
- A cursor is opaque. A `subtree`, `walk` or `spaces` cursor is bound to the whole request and to the requesting and effective actors; a post-list cursor to its filter. A cursor reused with different arguments, or for `subtree`, `walk` and `spaces` by another actor, is invalid.
- Pages are never short for authorization reasons: rows the caller may not see are skipped before the page is cut. If a `subtree`, `walk` or `spaces` read would end before it can fill a page within its visit budget, the read is refused as unavailable rather than returning a partial page.
- `Post.responses` is a connection with filters for stage, lane and the caller's own responses and an `order` of `MANUAL`, `NEWEST`, `OLDEST` or `MOST_ACTIVE`. Omit `first` or pass null to receive up to three responses. Both response channels reject `first: 0` because a page with no edge cannot supply a continuation cursor.
- Ordinary replies and private submissions have separate placement orders. Adding a private answer does not change the order assigned to an ordinary reply or a reply moved into the form.
