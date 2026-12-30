# Actors and membership

This page describes who can act in the system and how they come to hold roles: the generic actor concept and its kinds, accounts and licensing, roles and credentials, membership requests, acting on behalf of another actor, the actor lifecycle, platform roles and audit records.

The rules below are data wherever possible. Most of them are rows in `db/schema.sql` that are seeded from `db/seed/`, and the Go code in `internal/app/` reads those rows instead of branching on the actor kind. The authorization evaluator itself is covered in [authorization.md](authorization.md), and sign-in and sessions in [identity-and-sessions.md](identity-and-sessions.md).

## The actor concept

Every addressable thing is a row in the `entity` table: an id, an `entity_type`, a parent, an optional `handle` (the URL segment), a creator and timestamps. The table `entity_type_config` holds one row per entity type, and its `is_actor` flag marks the types that can act, hold credentials and be the subject of a membership flow.

An actor has the common `entity` row, a `profile` row (display name, tagline, description, location, images) when the type sets `requires_profile`, and usually one row in a specialization table named by `entity_type_config.specialization_table`.

Flows are written once over actors. A mutation whose subject is an actor takes that actor as an explicit argument (`apply(actor, target, answers)`, `joinSpace(actor, space)`, `setRoles(resource, actor, roles)`), and a difference between kinds is declared in the type row or the role rows. Example: display-name uniqueness is the key `unique_display_name` in the organization type's `options`, and one query (`ActorDisplayNameConflict` in `internal/adapter/postgres/queries/actors.sql`) applies it to any type that declares the key.

### Actor kinds

| Entity type | Table | What it is |
|---|---|---|
| `user` | `user` | A person. Holds email, first and last name, phone, `email_verified`, `status`. |
| `organization` | `organization` | A legal or informal body. Holds legal name, domain, website, contact email, a verification state and a status. |
| `virtual_contributor` | `agent` | An AI contributor (agent kind `vc`), a child of the account that hosts it. Points to an `ai_persona` and optionally to a knowledge space. |
| `service_actor` | `agent` | A non-human platform actor of kind `assistant`, `service` or `bot`. The seed creates the core service actor (handle `core`), and the startup bootstrap creates the platform assistant. |
| `space` | `space` | A space is also an actor (`is_actor` and `principal_capable` are true), so it can hold credentials on other resources. |
| `account` | `account` | The hosting container of a user or organization. Marked as an actor in the type table, not principal capable. |
| `guest` | `guest` | A session actor created when an anonymous visitor redeems an offer. Has a display name and an expiry. |
| `anonymous` | none | The single actor that every unauthenticated request evaluates as. |
| `parked_actor` | `parked_actor` | What a deleted or deactivated user, organization or guest becomes. See [Lifecycle](#deactivation-and-deletion). |

The GraphQL schema (`internal/adapter/graphql/schema/actors.graphql`) exposes `User`, `Organization` and `Agent` as specialized faces of the `Actor` interface, and `GenericActor` for any registered actor kind without a specialized face. `Agent.kind` is one of `VC`, `ASSISTANT`, `SERVICE`, `BOT`.

Type-level properties that the code reads for each actor type:

| Column in `entity_type_config` | Meaning |
|---|---|
| `principal_capable` | The type may hold privileges directly and may be acted for. |
| `authz_audiences` | The audiences (`anonymous`, `registered`) an actor of this type belongs to. |
| `authz_status_column` | The column that carries the actor's active state. |
| `membership_entry_role`, `membership_invitee_role` | The entry role and the invitee role of a resource type that has members. |
| `api_key_live_cap` | How many live API keys an actor of the type may have (10 for a user, 1 for a service actor, 0 otherwise). |
| `admin_list_privilege` | The platform privilege that admits the admin listing of this type. |
| `listing_exclusions` | Listings (`search`, `directory`, `members`, `mentions`) the type is left out of. |
| `creation_rules` | The parent type and privilege required to create one. |

## Creating actors

| Actor | How it is created | Required privilege |
|---|---|---|
| User | `IdentityProvisioner` in `internal/app/identity_provisioning.go` creates the user when an active identity is first seen at the identity provider, or binds the identity to an existing user with the same verified email. | None; the core service actor is recorded as author. |
| Organization | `createOrganization(blueprint, handle)`, served by `CreateOrganizationIntent` in `internal/app/actor_organization.go`. | `CREATE_ORGANIZATION` on the platform. |
| Virtual contributor | `createAgent(account, blueprint, handle)`, served by `CreateContributorIntent` in `internal/app/agent_create.go`. | `CREATE_VIRTUAL` on the account, plus free capacity in the `account-virtual-contributor` entitlement. |
| Space | `createSpace(input)`; see the spaces documentation. | `CREATE_SPACE` on an account or `CREATE_SUBSPACE` on a parent space. |
| Guest | Created inside the offer exchange when the caller is anonymous. | A live offer. |

Creation runs in one transaction. The SQL functions `create_user_graph` and `create_organization` in `db/schema.sql` write the whole graph together:

- A user gets its entity, profile, an account, the base account plans, the credential `owner` on itself, and `owner` and `admin` on its account.
- An organization gets its entity, profile, an account and the base account plans. The organization holds `owner` on its account. When a creating actor is given, that actor becomes `associate` and `admin` of the organization and `admin` of its account.
- A virtual contributor gets its entity under the account, an `ai_persona` entity and its knowledge source.

A new user's registration writes an audit entry of category `identity_provisioning` and the outbox fact `identity.registered.v1`. A consumer of that fact (`InvitationClaimConsumer` in `internal/app/membership_invite.go`) first joins the user to every organization whose domain rule matches (see [Joining](#joining)), then turns pending email invitations for the verified address into invitations addressed to the new user. An address the domain rule has just joined to an organization gets no invitation to its entry role, since the person is already a member, as for any invitation to a member; an invitation that also names another role (an admin or owner) is still addressed to the person, who answers it for that role: declining it leaves the person an associate.

### Handles

A handle is 1 to 64 characters of lower-case letters, digits and single hyphens. Types with `options.handle = "minted"` get a handle from `mint_handle`, which derives it from the display name and adds a numeric suffix until it is free, reading the candidates in growing windows. When a concurrent creation commits the minted handle first, `create_entity_with_profile` mints again, so two people with the same name signing up at once both get a handle. The function `handle_allowed` rejects names in the `reserved_handle` table (seeded from `db/seed/platform/reserved_handle.tsv`).

Handles are unique per entity type and parent. Virtual contributor handles are unique across the whole platform.

## Updating and renaming

`updateActor(id, about, handle, tags, fields)` patches any actor (`ActorService.UpdateActor` in `internal/app/actor_service.go`). It requires `UPDATE` on the actor, plus the declared write privilege of each attribute it sets; a new handle also needs the type's `UPDATE_NAMEID`. One transaction applies the profile patch, the identity fields the type declares in `options.identity_fields`, the handle, the tags and the attributes.

- A null profile field is left unchanged; it does not clear the value.
- A user's email is not writable through this mutation.
- An organization's display name must differ from every other organization's display name, on create and on rename. The match is exact. Users and virtual contributors have no such rule. The reason is stored with the declaration: organizations are selected by name.
- A handle change goes through the same grammar, reservation and uniqueness checks as minting.

Related mutations in the same schema file: `setLabels` (tags, skills, keywords), `upsertLink` and `deleteLink` (profile links), `updateAgent` (agent configuration, knowledge source, `listed`, search visibility) and `setOrganizationVerification`.

A contributor's manager can read and set `knowledgeContentsVisible` when the selected source is the contributor's own knowledge base. The setting uses the existing `contents_visible` fact and the contributor's `UPDATE` privilege. An omitted setting preserves the current value.

Organization verification is a state machine in `lifecycle_transition` (kind `organization:verification`). `OrganizationVerification.Apply` in `internal/app/actor_verification.go` reads the edge for the event and checks that edge's one privilege on the organization.

| From | Event | To | Privilege |
|---|---|---|---|
| `not_verified` | `verification_request` | `verification_pending` | `REQUEST_ORGANIZATION_VERIFICATION` |
| `verification_pending` | `manually_verify` | `manually_verified` | `VERIFY_ORGANIZATION` |
| `verification_pending` | `reject` | `rejected` | `REQUEST_ORGANIZATION_VERIFICATION` |
| `manually_verified` | `reset` | `not_verified` | `VERIFY_ORGANIZATION` |
| `rejected` | `reopen` | `not_verified` | `VERIFY_ORGANIZATION` |
| `rejected` | `archive` | `archived` | `VERIFY_ORGANIZATION` |

## Accounts and what they host

Every user and every organization has exactly one account, a child entity of its owner (unique index `uq_one_account_per_owner`). The `account` table has no columns of its own; the tree and the credentials carry everything.

An account hosts:

- top-level spaces, through `space.account_id` on the root space;
- virtual contributors, innovation packs and innovation hubs, as child entities of the account.

`User.hosted` and `Organization.hosted` require `READ_USERS` on the platform and return `null` to signed-out viewers and guests. Registered viewers get the profile’s hosted resources according to its discovery scope and account-read rules.

`AccountSummary` in `internal/adapter/graphql/schema/viewer.graphql` exposes the host, the hosted resources, the plan assignments, the entitlements with their usage, and `canCreate` answers per creatable kind.

`transfer(id, account)` moves a hosted root space, pack, hub or virtual contributor to another account (`SpaceWriteService.Transfer` in `internal/app/transfer.go`). It needs `TRANSFER_RESOURCE_OFFER` on the source account and `TRANSFER_RESOURCE_ACCEPT` on the target account, and it is refused when the target account has no capacity for the resource.

Account roles are kept aligned with the owner. A user owns and administers its own account. An organization's admins and owners hold `admin` on the organization's account and lose it with their last such role (`alignAccountAdmin` in `internal/app/membership_roles.go`).

## Licensing and entitlements

Licensing is three tables in `db/schema.sql`:

| Table | Content |
|---|---|
| `license_plan` | The plan catalogue. A plan has a name, a scope (`account` or `space`), a tier, a sort order, `enabled`, `requires_contact`, pricing and `auto_assign_to`. |
| `plan_entitlement` | The entitlements a plan grants. A null quantity is a flag; a number is a limit. |
| `plan_assignment` | A plan assigned to one account or space, with assigner, time, optional expiry and optional `external_ref` (a billing reference). |

Entitlements are not stored per target. They are computed at read time from the active assignments of enabled plans, by the SQL functions `account_entitlements` and `space_entitlements`:

- Account quantities combine by maximum across the account's plans.
- Space entitlements are flags, read from the plans of the hosted root space, so a subspace has the entitlements of its root.
- Usage is counted from what the account hosts (root spaces, virtual contributors, packs, hubs).

The entitlement vocabulary is the `entitlements` object in the account type's `options`:

| Entitlement | Scope | Type |
|---|---|---|
| `account-space-free`, `account-space-plus`, `account-space-premium` | account | quantity, gates space creation |
| `account-virtual-contributor`, `account-innovation-pack`, `account-innovation-hub` | account | quantity, gates creation |
| `account-ai-assistant-tokens-month` | account | quantity |
| `space-free`, `space-plus`, `space-premium` | space | flag |
| `space-flag-whiteboard-multi-user`, `space-flag-memo-multi-user`, `space-flag-save-as-template`, `space-flag-office-documents`, `space-flag-memo-signing`, `space-flag-virtual-contributor-access` | space | flag |

Plans are assigned in three ways:

1. **Automatically.** A plan whose `auto_assign_to` contains the owner's type is assigned when the account is created (`assign_account_base_plans`) or when a top-level space is created on it (`assign_space_base_plans`). The schema seed contains the account plan `Base account`, assigned to every new user and organization account.
2. **By a platform role.** The user type declares `account_plan_by_platform_role`: while a user holds `feature-beta-tester` or `feature-vc-campaign`, the user's account holds the plan `ACCOUNT_LICENSE_PLUS`. The assignment is removed when the user holds neither role.
3. **Explicitly.** `assignPlan` and `revokePlan` need `READ` on the target and `GRANT` on the licensing node. The plan's scope must match the target's type.

The plan catalogue is read with `plans(scope)` under `READ` on the licensing node. It is changed with `upsertPlan` (`CREATE` or `UPDATE` on the licensing node) and `deletePlan` (`DELETE`). See `internal/app/licensing.go`.

The startup bootstrap (`db/seed/platform/bootstrap/`) creates the space plans `SPACE_LICENSE_FREE`, `SPACE_LICENSE_PLUS`, `SPACE_LICENSE_PREMIUM` and `SPACE_LICENSE_ENTERPRISE`, the account plan `ACCOUNT_LICENSE_PLUS` and six feature plans. `ACCOUNT_LICENSE_PLUS` grants 3 free spaces, 3 virtual contributors, 3 innovation packs, 1 innovation hub and 10,000,000 assistant tokens per month.

Creating a hosted resource checks the creation privilege first and the entitlement capacity second. A caller with `ACCOUNT_LICENSE_MANAGE` on the account may create past the capacity (`admitCatalogueCreation` in `internal/app/account_catalogues.go`).

## Roles and credentials

A role held by an actor on a resource is one row in `credential`: `actor_id`, `resource_id`, `role`, the issuer, an optional `granted_via` (the membership request or attestation that produced it) and an optional expiry. A triple (actor, role, resource) is unique. Expired credentials do not count. Granting a triple whose row has expired renews that row in place; granting one that is still live is refused as a conflict.

Which roles exist on which resource type, and for which actor types, is declared in `credential_allowed_role` (seeded from `db/seed/types/credential_allowed_role.tsv`). A row with a `resource_id` overrides the type-level row for that one resource.

| Column | Meaning |
|---|---|
| `actor_type` | An exact actor type, or any. An exact row wins over the any row. |
| `entry_modes` | How an actor may obtain the role itself: `join`, `apply`, `invite`. |
| `grant_privilege`, `revoke_privilege` | The privilege needed on the resource to add or remove the role. |
| `min_holders`, `max_holders`, `count_scope` | Holder limits, counted per actor type or across the role. |
| `requires_entry_role` | The role the holder must already have on the same resource. |
| `requires_same_role_in_parent` | The holder must hold the same role on the parent resource. |
| `parent_types` | Restricts the row to resources under a given parent type. |
| `acts_for` | Holding the role lets the holder act for the resource. See [Acting on behalf](#acting-on-behalf-of-another-actor). |
| `principal_roles` | Which role holders of a holding actor share in the credential. Null inherits the holder type's `authz_principal_roles`; empty shares with none. |
| `direct_grant_new_holder` | Whether the role may be given directly to an actor that is not yet a member: `never`, `subspace_only`, `same_account_at_root`. |
| `holders_read_privilege` | The privilege needed to list holders (platform roles). |

Seeded roles on the main resource types:

| Resource | Role | Notes |
|---|---|---|
| space | `member` | Entry role. Users may join, apply or be invited; other actor types are invited. In a subspace the holder must also be a member of the parent. Grant `ASSIGN`, revoke `GRANT`. |
| space | `lead` | Requires `member`. Maximum 2 users, 1 virtual contributor, and 2 organizations at top level or 9 in a subspace. |
| space | `admin` | Requires `member`. |
| space | `invitee`, `inviter` | `invitee` is given with an open invitation. `inviter` is given to an admin of a subspace on its parent space, with the first admin credential on a child of that parent, and removed with the last. The parent's `subspace_invites` setting decides whether it lets the holder invite. |
| space, post, document | `guest-viewer`, `guest-contributor` | Guest actors only. |
| organization | `associate` | Entry role. Users apply or are invited. |
| organization | `admin` | Requires `associate`. Maximum 6. |
| organization | `owner` | Requires `associate`. Between 1 and 3. |
| account | `owner` | Exactly one: the hosting user or organization. |
| account | `admin` | Users. |
| user | `owner` | The user itself. |
| platform | see [Platform roles](#platform-roles-and-administration) | |

### Changing roles

`setRoles(resource, actor, roles)` makes the actor's roles on the resource exactly the given set (`MembershipRoleService` in `internal/app/membership_roles.go`). In one transaction it:

1. reads the declarations for the requested and the held roles;
2. checks the grant privilege of every added role and the revoke privilege of every removed role, with `READ` on the resource;
3. refuses a removal that would leave a role under its `min_holders`;
4. admits each addition by direct placement, or because the actor already holds the entry role, and refuses one that would exceed `max_holders`;
5. writes the difference. Removing the entry role also removes the roles that require it and the actor's roles in the subspaces;
6. appends an audit entry with the granted and removed roles and the revoked credential ids, and enqueues `member.joined.v1` when the entry role was gained.

`leave(resource, actor, role)` removes the caller's own membership under `SELF_LEAVE`, or one named role. Leaving as the last `owner` or `admin` is refused. A caller with `GRANT` on another actor may make that actor leave.

Reads: `members(resource, ...)` pages the holders, `rolePolicies(resource)` returns the limits and current holder counts per role and actor type, and `candidates(resource, role, entry)` lists the actors a role could be given to directly (`DIRECT`) or invited to (`INVITE`).

`members` checks a holder's `READ_META` only for the holders its page needs: in name order after the cursor, first `first`+1 holders, then twice as many as the span before, until the page is full or no holders are left. Each span is one statement. A holder's name is in its profile, not in its credential, so a round reads the credential keys of the holders after the cursor and keeps the first span by name. Rules, verdicts and faces are read for that span only. A holder whose face the caller may not read never takes a slot. Its `totalCount` checks every holder in a statement of its own, which runs only when the request selects `totalCount`. `candidates(entry: DIRECT)` reads its sources' keys the same way and checks eligibility for one span of the page size at a time.

#### Organization role-limit errors

Read the GraphQL error code from `extensions.code`. Each refusal also returns the lowercase role name in `extensions.role` and the numeric holder limit in `extensions.limit`. The table shows the default limits.

| Code | `role` | `limit` | When it is returned |
|---|---|---:|---|
| `ORGANIZATION_ADMIN_LIMIT_REACHED` | `admin` | 6 | `setRoles` would add a seventh Admin. |
| `ORGANIZATION_OWNER_LIMIT_REACHED` | `owner` | 3 | `setRoles` would add a fourth Owner. |
| `ORGANIZATION_OWNER_REQUIRED` | `owner` | 1 | `setRoles` or `leave` would remove the last Owner. |

## Membership

All membership flows use one table, `membership_request`. A request is an entity whose parent is the resource it targets. Its `kind` selects a lifecycle machine from `lifecycle_transition`.

| Kind | Direction | Addressee | Open states | Closed states |
|---|---|---|---|---|
| `membership_application` | inbound | the applying actor | `new`, `approving` | `approved`, `rejected`, `archived` |
| `membership_invitation` | outbound | an actor | `invited`, `accepting` | `accepted`, `rejected`, `cancelled`, `archived` |
| `platform_invitation` | outbound | an email address with no user yet | `invited` | `cancelled`, `archived` |
| `membership_offer` | outbound | whoever presents the token | `open` | `cancelled` |

A request stores the roles it is for (the entry role first), a welcome message or the applicant's answers, a language, the decider and decision time, and an optional expiry.

### Joining

`joinSpace(actor, space)` grants the entry role at once when the actor holds `JOIN` on the space. The seeded rules give `JOIN` when the space's `membership_policy` fact is `open`, and to an associate of a top-level space's trusted organization. A subspace join also grants the entry role on the ancestor spaces the actor is not yet in (an expired membership counts as not in, also when the actor is a member of the direct parent), and only when the actor holds `JOIN` on every one of them; a space's `can.join` answers the same check: otherwise it grants nothing and is refused with `joining requires membership on the parent` (`VALIDATION`). Approving an application to a subspace still adds the missing ancestor spaces when each of them inherits parent rights and allows subspace invitations, and accepting an invitation made for the parent chain adds them too.

`joinOrganization(actor, organization)` needs `READ` on the organization and a domain match: the user's email is verified, its domain equals the organization's `domain`, the organization is `manually_verified`, and the organization's setting `allow_domain_join` is true. The same rule runs without a request at two moments: at registration, and when the person's address first becomes verified (`identity.email_verified.v1` with `became_verified`). It applies to every matching organization, one the person was invited to included: an invitation decides the role, not whether the rule joins. It does not run when an already verified address changes, so a person who left an organization, or was removed from it, is not added back by verifying another address on its domain. That holds because an address is not unverified in between: an email change made through the server writes the new address and its verification in one provider write, and fails if the provider reports the address unverified, and the Kratos `profile` settings method, which could set an unverified address, is switched off (legacy `.build/ory/kratos/kratos.yml:82-85`; the development configuration here, and the same setting in a deployed Kratos).

A space's or an organization's `can.join` and `can.apply` are those verdicts, offered only to a viewer with no standing there: a member (a holder of the entry role), a viewer with an open application and a viewer with a pending invitation are offered neither, because the calls refuse them. The standing is the one behind `membership { status }`. When some space face of the document selects it (a status, a request, a joining preview, or a join or apply flag), the page reads the viewer's open requests (`ViewerOpenRequests`) once, keyed by the id of every space face it resolved, wherever the face sits (a page row, an ancestor, a child or a sibling, a space a post lists), and each face carries it: nothing counts levels or steps from a face, so `parent`, `subspaces` and children nest in any order. A document that selects no standing reads none. The read runs when the read scope that loaded the document ends, so every face the document holds is there, whichever entry point loaded it: the spaces a post's content lists, the children of `Space.subspaces` loaded in rounds, an account's hosted spaces, the viewer's own document. The one standing read made earlier is the request a point page selects with its summary fields: its statement needs the request's creator, so the page reads the viewer's request on the root (and on its parent) before the statement, and the document's other faces are read once, together, at the end. A parent read as a reference answers its status, request and joining preview from the standing it carries; the rest of a reference's membership (`roles`) is page-only and stays null. The views of the requests the faces carry are one batch, read when a request or a joining preview is asked. A subspace's join also needs the self-join's ancestor check, one statement that reads the missing ancestors with the viewer's `JOIN` verdict on each, top-down: it is the second arm of the standing statement (`ViewerOpenRequests` with the parents). `joinSpace` and the join preview run it with no face scoped; a document that asks the join flags passes the parents of its subspaces whose standing it does not already know to be held, and the rows come after the standing rows, so the flags cost no statement of their own beyond the standing. A document that asks only `membership { status }` or the request passes no parent, and the arm returns no row. An organization's join also needs the domain rule below.

### Applications

`apply(actor, target, answers)` needs `APPLY` on the target; the seeded rules give it on a space whose `membership_policy` is `applications`. The answers are validated against the target's current application form (attribute `core.application_form`) and stored on the request as a frozen copy, so later edits of the form do not change the history. An actor that is already a member, or already has an open application or invitation, is refused.

On spaces, the application form and membership preview use `READ_META`, the legacy About visibility tier. The join preview also checks `JOIN` before returning placements for a new direct join: it offers them only when the viewer holds `JOIN` on the space and on every ancestor space it would add, and otherwise returns the same refusal as the join. An omitted or blank required application answer returns `FORM_ANSWER_REQUIRED`.

`respondToRequest(id, event)` then runs one transition:

| From | Event | To | Privilege on the request |
|---|---|---|---|
| `new` | `APPROVE` | `approving` then `approved` | `GRANT` |
| `new` | `REJECT` | `rejected` | `UPDATE` |
| `rejected` | `REOPEN` | `new` | `UPDATE` |
| `rejected` | `ARCHIVE` | `archived` | `UPDATE` |

`APPROVE` moves the request to `approving`, grants the entry role and completes to `approved` in the same transaction. A request in `approving` can still be rejected.

### Invitations

`invite(resource, input)` needs `INVITE` on the space or organization. The input lists actors and email addresses, optional extra roles, a message and a language. Each address gets its own outcome, and the others are still processed:

`SENT`, `ALREADY_MEMBER`, `ALREADY_INVITED`, `OPEN_APPLICATION`, `NOT_ALLOWED`, `PARENT_NOT_AUTHORIZED`, `ROLE_LIMIT_REACHED`, `ORGANIZATION_NOT_ACCEPTING_INVITATIONS`, `ORGANIZATION_LEAD_ROLE_LIMIT_REACHED`, `EXTRA_ROLE_LIMIT_REACHED`.

- An email that belongs to an active user is addressed to that user.
- An unknown email produces a `platform_invitation`. When a user later registers or verifies that address, the invitation is claimed: it moves to `archived` and a `membership_invitation` addressed to the user is created.
- Pending invitations count toward `max_holders`.
- An organization is only invited to a space when its setting `allow_space_invitations` is true.
- Inviting a virtual contributor to a space needs the space entitlement `space-flag-virtual-contributor-access`.
- A sent actor invitation gives the invitee the `invitee` role, linked to the request. The role is removed when the request leaves its open states.

| From | Event | To | Privilege on the request |
|---|---|---|---|
| `invited` | `ACCEPT` | `accepting` then `accepted` | `ROLESET_ENTRY_ROLE_INVITE_ACCEPT` |
| `invited` | `REJECT` | `rejected` | `UPDATE` |
| `invited`, `accepting` | `CANCEL` | `cancelled` | `DELETE` |
| `rejected` | `ARCHIVE` | `archived` | `UPDATE` |

Acceptance grants the entry role, then each extra role. An extra role that cannot be granted is recorded in `withheld_roles` with a reason (`role_limits`, `standing_lost`, `self_offer`, `offerer_deleted`) and the acceptance still succeeds. On an organization the offered extra roles are granted only while the offering actor still holds `INVITE` on it (its admins and owners, and Support); otherwise they are withheld as `standing_lost`. On an organization, the admins' "invitation accepted" e-mail and in-app notice (`withheld_roles` in its payload) name each withheld role. The seeded rules give the accept privilege to the admins of the invited actor's account: a user for itself, an organization's admins and owners for the organization.

`resendInvitation(id)` sends a pending email invitation again, under `INVITE` and a per recipient rate limit. `requests(resource | actor, state)` pages readable requests. By default, applications in `new`, `approving`, `approved` or `rejected` and invitations in `invited`, `accepting`, `accepted` or `rejected` remain visible. Archived and cancelled requests are omitted from both the page and the total. An explicit `state` selects that state under the same read permissions. Each request's `READ` and its resource's `READ_META` are checked in the same doubling spans as `members`, newest first, only for the requests the page needs. A resource's requests are read from its newest-first index starting at the cursor, and the read stops at the span. An actor's requests keep their creation time in another table, so their round reads the actor's request keys after the cursor. The total checks every request in a statement of its own and runs only when `totalCount` is selected.

Parking an applicant rejects and archives their pending application, preserving the row. Scrub clears the application's answers, email and message.

`Viewer.pendingInvitations` and `Viewer.pendingApplications` list the caller's own open requests, including invitations to actors the caller acts for.

An organization invitation to an unregistered address uses an email-only purpose. The initial send and the resend name the inviting actor, the organization and the offered roles, and link to pending invitations.

An applicant may withdraw a new application through `respondToRequest(id, "cancel")` using `DELETE` on their request. The runner records `cancelled`, removes the request from pending lists and allows a new application.

### Offers

An offer is a bearer invitation (`OfferService` in `internal/app/offer.go`). `createOffer(target, role, expiresAt, useLimit)` returns a token once; only its SHA-256 hash is stored. Whoever presents the token receives the role on the target, with the offer's expiry and within its use limit. A role that requires the target's entry role (an admin, lead or owner) comes with it, as in an accepted invitation, and only while the offer's issuer still holds `INVITE` on the target; otherwise, when the role's maximum is reached, or when the bearer is the issuer, the bearer gets the entry role alone. A bearer's roles from one offer count as one use. An anonymous bearer first gets a `guest` actor and a guest session. When that visitor later signs in, the guest's grants move to the user. `revokeOffer(id)` cancels the offer under `DELETE` on it.

### A space as a member of another space

The member role on a space has rows for any actor type, with entry mode `invite`. A space is an actor, so one space can be invited to another and hold `member` there. Those rows leave `principal_roles` null, which inherits the holding type's `authz_principal_roles`. For the space type that is `{admin, lead}`: the membership a space holds is shared with that space's admins and leads.

## Acting on behalf of another actor

Each request carries two actor ids (`ActorContext` in `internal/app/actor.go`): the `Requester`, who is authenticated, and the `Effective` actor, whose privileges are evaluated. They are equal unless the request acts for someone else.

A requester is admitted to act for another actor in one of two ways, both decided in the database by `authz_subject_of`:

1. **Structural agency.** The requester holds a role on the subject whose declaration has `acts_for = true`, and the subject's type is principal capable. Seeded: `admin` and `owner` of an organization, and `admin` and `lead` of a space. Function `actor_acts_for`.
2. **An act-as grant.** A row of attribute `core.delegation_grant` in `entity_actor_attribute` between the two actors. Its mask can limit the acting to listed privileges and resources, and its `reveal_performer` flag chooses who is shown as the author.

Both actors must be active. `ResolveActingIdentity` and `ActAs` in `internal/app/acting_identity.go` bind the admitted pair to one intent. What the intent writes is attributed to the effective actor, or to the requester when a grant says to reveal the performer. Audit entries always record both ids.

Mutations that accept an `onBehalfOf` argument use this path, for example `sendContactMessage` and conversation creation. The message names the represented actor as sender and records the requester as initiator.

## Deactivation and deletion

Deleting or deactivating a user, organization, guest, account or virtual contributor is called parking (`ActorLifecycle` in `internal/app/actor_lifecycle.go`). The entity id is kept for ever, so references from content and history stay valid. The entity's type changes to `parked_actor`, its handle is cleared, its specialization row is removed, and a `parked_actor` row records the original type, the mode, the time and who parked it. Parking a user or an organization parks the account it owns in the same transaction.

| Mode | Available for | Effect | Reversible |
|---|---|---|---|
| `SCRUB` | user, organization | Personal data is erased. | No |
| `KEPT` | user, guest, account, virtual contributor | The specialization row is saved in `parked_actor.retained`. | Not yet (see below) |

GraphQL exposes both modes for users and `SCRUB` only for organizations. Guests, accounts and virtual contributors expose `KEPT` only. `restoreActor(id)` still answers `RESTORE_NOT_AVAILABLE`.

Both modes remove the actor's credentials, API keys and the credentials others hold on it, and end its sessions. The organization admin notices those credentials let someone read are deleted with them. A parked actor is left out of search, directory, member and mention listings, and its privileges are capped at `READ_META`. Its public face is "Deleted user", "Deleted organization", "Deleted account" or "Deleted virtual contributor". Open invitations and applications of the parked actor leave their actionable states through the declared transitions.

`SCRUB` also resets the profile to that face, removes profile links, attributes, labels, gallery items and file rows (with their document-editing tokens; the stored bytes stay), clears message bodies the actor sent, clears email, answers and message on its membership requests, removes its notifications, and nulls the declared personal keys in audit entries about it.

Authority:

- A live user or organization is scrubbed by whoever holds `PARK_ACTOR_SCRUB` on it. The rules give it to the user for itself, to an organization's admins and owners and to Content Full Access (through `DELETE` on it), to Platform Support (through `DELETE_ORGANIZATION`), and for users to the platform role `users-admin`, which has no organization delete path. A user deleting their own account must choose `SCRUB` and needs a fresh sign-in.
- Parking another user in `KEPT` mode requires `PLATFORM_USERS_ADMIN` on the platform. An organization has no `KEPT` mode.
- A live guest is parked by whoever holds `PARK_ACTOR_SCRUB` on it. A live account or virtual contributor is parked by whoever holds `DELETE` on it.
- Changing an actor that is already parked needs the platform privilege declared for its original type: `PLATFORM_USERS_ADMIN` for users, guests and organizations, `PLATFORM_CONTENT_FULL_ACCESS` for accounts and virtual contributors. The same holds for `restoreActor(id)` once it is available.

Parking is refused with `ACCOUNT_DELETION_BLOCKED` while a blocker exists. `deletePreflight(id)` returns the same decision in advance, with counts and samples per blocker (`internal/app/delete_preflight.go`). It can be stricter than `parkActor` for a guest, who may hold the self-parking privilege without `READ`: `parkActor` treats that privilege as enough to read the guest for the check, the preview does not. The query serves every deletable node, so the blocker kinds in `delete_blocker_kind` cover spaces too:

| Blocker | Applies to | Meaning |
|---|---|---|
| `HOSTED` | actor | The actor's account still hosts spaces, virtual contributors, packs or hubs. |
| `LAST_HOLDER` | actor | The actor is the last holder of a role an organization requires. |
| `CHILD_SPACES` | space | The space still has child spaces. |
| `KNOWLEDGE_USERS` | space | A virtual contributor uses the space as its knowledge source. |

Restoring recreates the specialization row and the handle from the retained snapshot. It does not bring back roles or memberships; the actor has to join again.

The identity provider is updated after the commit through the outbox: parking an actor from GraphQL deletes the provider identity and its browser sessions and consent grants (`ActorLifecycleConsumer`). Restoring the actor in the service recreates its rows but cannot bring a deleted identity back, so no reactivation is queued for it; reactivation happens only for an identity that still exists, as after a park that came from the provider. In the other direction, an identity that is deactivated at the provider parks the actor as `KEPT` and keeps the identity, inactive and still bound; its sessions and device grants are revoked in the same transaction. A later reactivation at the provider restores nothing. Signing up again with the same email waits until the provider has processed the deletion command.

Virtual contributors are parked like other actors, and a space deletion parks the virtual contributors that use the space as their knowledge source (see [Deletion](spaces-and-content.md#deletion)). Service actors do not park. An agent has its own states in `lifecycle_transition` (kind `agent`): `initializing`, `ready`, `failed`, `disabled`, with the events `enable`, `disable` and `reingest` under `UPDATE`.

## Platform roles and administration

Platform roles are ordinary credentials on the platform entity. There is no catch-all administrator privilege: each administrative action is bound to one specific privilege.

| Role | Privileges granted on the platform node by the seeded rules |
|---|---|
| `roles-admin` | `PLATFORM_ROLES_ASSIGN`, `PLATFORM_ROLE_HOLDERS_READ`, `FEATURE_ROLE_ASSIGN`, `SET_SERVICE_PROFILE` |
| `users-admin` | `PLATFORM_USERS_ADMIN`, `PLATFORM_SECOND_FACTOR_RESET`, `FEATURE_ROLE_ASSIGN`, `FEATURE_ROLE_HOLDERS_READ` |
| `settings-admin` | `PLATFORM_SETTINGS_ADMIN` |
| `operations-admin` | `PLATFORM_OPERATIONS_ADMIN` |
| `support` | `CREATE_ORGANIZATION`, `PLATFORM_FORUM_MANAGE`, `PLATFORM_SECOND_FACTOR_RESET`, `PLATFORM_SUPPORT_LISTS_READ` |
| `content-full-access` | `PLATFORM_CONTENT_FULL_ACCESS`, `PLATFORM_PROMOTE_MANAGE`, `READ`, `CREATE`, `UPDATE`, `DELETE` |
| `license-manager` | `PLATFORM_LICENSING_LISTS_READ`, `PLATFORM_PROMOTE_MANAGE` |
| `resource-admin` | `TRANSFER_RESOURCE_OFFER`, `TRANSFER_RESOURCE_ACCEPT`, `PLATFORM_SECTION_TRANSFER` |
| `audit-reader` | `PLATFORM_AUDIT_READ`, `PLATFORM_ROLE_HOLDERS_READ` |
| `spaces-reader` | none on the platform node; `READ` on spaces and accounts |
| `feature-organization-creator` | `CREATE_ORGANIZATION` |
| `feature-virtual-assistant` | `ACCESS_VIRTUAL_ASSISTANT` |
| `feature-beta-tester`, `feature-vc-campaign` | none; they carry the account plan described above |

Every platform role also grants `SELF_LEAVE`. The grants these roles have on other entity types, and the implications between privileges, are in `db/seed/rules/grant_rule.tsv` and `db/seed/rules/implication.tsv`.

Assignment rules:

- `setPlatformRoles(actor, roles)` and `setPlatformRole(actor, role, held)` change platform roles. The roles in the first block of the table need `PLATFORM_ROLES_ASSIGN`; the `feature-*` roles need `FEATURE_ROLE_ASSIGN`.
- Users and service actors can hold the administrative roles. Users and organizations can hold the `feature-*` roles.
- A caller cannot change its own platform roles.
- `roles-admin` must always have at least one holder.
- `audit-reader` cannot be combined with another role that has the same grant privilege.
- `spaces-reader` requires a service actor or a user marked with the `core.service_profile` attribute.
- A change writes an audit entry and the fact `platform.role.changed.v1`.
- A change to a role other than a `feature-*` role notifies every user who holds `roles-admin` and can read the user whose role changed (`platform_admin_user_global_role_changed`; email on by default, in-app and push off), the admin who made it included, except that this admin gets no push about their own change.

Administrative operations and the privilege each one checks:

| Operation | Privilege |
|---|---|
| `actors(filter)` admin listing | The listed type's `admin_list_privilege` (`PLATFORM_LIST_USERS`, `PLATFORM_LIST_ORGANIZATIONS`, `PLATFORM_LIST_VIRTUAL_CONTRIBUTORS`), or, with a `platformRole` filter, only the role's holders-read privilege (`PLATFORM_ROLE_HOLDERS_READ`, `FEATURE_ROLE_HOLDERS_READ` for a feature role); an `email` or `nameOrEmail` term adds no privilege of its own: names match for every admitted caller, and a user matched only by address is kept only where the caller holds `READ_USER_PII` on that user, as is a row's shown email |
| `actors(filter)` ordinary directory | `READ_USERS` on the platform; a virtual contributor under a discovery scope other than public is listed only to a viewer who may update it (a direct link, or the host's own organization for anyone outside that account) |
| `identities(...)`, `adminChangeEmail`, `ops("delete-identity")` | `PLATFORM_USERS_ADMIN` |
| `adminResetUserSecondFactor` | `PLATFORM_SECOND_FACTOR_RESET` |
| `setAttribute` on the platform, `setPlatformWellKnownVirtualContributor` | `PLATFORM_SETTINGS_ADMIN` |
| Search reindex | `PLATFORM_OPERATIONS_ADMIN` |
| `setPromotion(id, promote)` | `PLATFORM_PROMOTE_MANAGE` |
| `mintApiKey` for an actor | `ACTOR_API_KEY_MINT` on that actor |
| `auditEntries(...)` | `PLATFORM_AUDIT_READ` |

The admin listing reads each listed kind in page order (by handle, or by creation time with oldest first) from the cursor through that kind's index, and stops at the span. It then applies the row filters to those rows. One evaluator call answers the admission and the span's address matches. The `canAcceptTransfer` filter checks `TRANSFER_RESOURCE_ACCEPT` only on the accounts of the span's matches, in the same doubling spans as `members`, and `READ_USER_PII` is asked only for the rows the page still needs. Its `totalCount` checks every match's account in a statement of its own and runs only when selected. The ordinary directory (`actors(filter: {types})`) and `mentionCandidates` read each kind in creation order from the cursor through the kind's own index, stopping at the span. A mention prefix or a private community's members are found first and their keys are read after the cursor. `actors(filter: {ids})` faces a batch that fits its page at once; a larger batch is ordered by creation time and faced in those spans, so an actor whose face the caller may not read never takes a slot.

Promotion is a boolean fact named `promote` on a space, an innovation pack or a virtual contributor (`PromotionService` in `internal/app/promotion.go`). Discovery listings show promoted items first. Every successful `setPromotion` call writes an audit entry, including a call that sets the value it already had. The `promote` field reads as null for a caller without the privilege.

At startup the bootstrap (`db/seed/platform/bootstrap/steps.tsv`) creates what is missing: the platform assistant, a host organization, the bootstrap users with their platform roles from `users.tsv`, the plan catalogue and a default space.

## Audit records

Administrative and identity operations append rows to `audit_entry` (`internal/domain/audit/audit.go`). A change to the database and its audit entry are written in the same transaction.

| Column | Content |
|---|---|
| `category`, `action` | What happened. Categories are declared in `db/seed/attributes/audit_category.tsv`. |
| `initiator_id` | The requester of the bound acting pair, unless the writer credits another actor (`audit.Write.Initiator`): the acceptance of an audited organization invitation is credited to the offerer. |
| `effective_actor_id` | The effective actor of the bound acting pair. |
| `initiator_role` | `self`, `system`, `service`, `platform_admin`, or `platform_<role>` (for example `platform_support`, `platform_users_admin`): the owning platform role that authorised the action, from `audit.Repository.AuthorisingRole`. Empty when the action is on oneself or no owning role is held. |
| `subject_id` | The entity the entry is about. |
| `outcome` | For example `requested`, `completed`, `committed`, `failed`, `created`, `linked`, `refused`. |
| `correlation_id` | Links the outcome of a multi-step operation to its request entry. |
| `payload` | Details as JSON. |

Categories used by the features on this page:

| Category | Written by |
|---|---|
| `identity_provisioning` | User creation or identity binding at registration |
| `space`, `organization_administration`, `platform_role_assignment` | Role changes on a space, on an organization or account, and on the platform; a platform change refused by an assignment rule writes one `refused` entry with `payload.rejectedRule` |
| `organization_administration` | Platform Support's membership actions on an organization's actor and e-mail requests (below) |
| `actor_parked`, `actor_restored` | Parking and restoring an actor |
| `platform_resource` | Promotion changes, resource transfers, pack and hub deletion by a platform operator; `delete_form_response` / `resource_deleted` when a holder of `content-full-access` or `support` deletes another's form response |
| `platform_operations` | `ops` commands and reindex requests |
| `email_change`, `password_change`, `authentication` | Identity operations |
| `mcp_api_key` | API key minting and revocation |

Membership entries on an organization are named `<verb>_<request kind>` and carry the request id as `correlation_id`, outcome `committed`, and a payload of ids and role names only (`resource`, `request`, `kind`, `roles`, and for an answer `event` and `state`). An invitation sent under Platform Support writes `send_<kind>` (for example `send_membership_invitation`); an answer given under Platform Support writes the answered event in lower case (`cancel_membership_invitation`, `approve_membership_application`, `reject_membership_application`, …). An acceptance of an invitation whose first correlated entry exists writes `accept_<kind>` credited to that entry's initiator and role, while `effective_actor_id` stays the accepting actor; it writes nothing when that initiator was deleted. An organization e-mail invitation sent, resent or revoked under Platform Support writes `send_platform_invitation`, `resend_platform_invitation` or `cancel_platform_invitation`. The request ID links those entries, and neither the payload nor the subject exposes the recipient's address. Claiming an invitation with an audited send links its attribution to the new addressed request so acceptance credits the original offerer. Space requests and actions by organization admins without an owning platform role write no membership entry.

Operations that also call the identity provider write two entries: one with outcome `requested` before the call, and one with the final outcome that carries the first entry's id as `correlation_id`.

`auditEntries(subject, initiator, category, from, to)` pages entries newest first (`AuditReadService` in `internal/app/audit_read.go`). A category can declare `pii_keys`; those payload keys are returned as null unless the caller holds `READ_USER_PII` on the subject.
