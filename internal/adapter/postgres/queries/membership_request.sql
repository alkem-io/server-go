-- name: MembershipResource :one
-- The addressed resource with its parent and the type's declared entry and invitee roles.
SELECT e.entity_type::text AS entity_type,e.parent_id,p.entity_type::text AS parent_type,
 COALESCE(cfg.membership_entry_role::text,'')::text AS entry_role,COALESCE(cfg.membership_invitee_role::text,'')::text AS invitee_role,
 ARRAY(SELECT DISTINCT r.role::text FROM credential_allowed_role r WHERE r.resource_type=e.entity_type
  AND (r.resource_id IS NULL OR r.resource_id=e.id) ORDER BY 1)::text[] AS declared_roles,
 ARRAY(SELECT jsonb_array_elements_text(t.value_schema#>'{properties,language,enum}') FROM attribute_type t
  WHERE t.namespace='core' AND t.name='user_settings')::text[] AS languages
FROM entity e JOIN entity p ON p.id=e.parent_id JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
WHERE e.id=sqlc.arg(resource)::uuid;

-- name: MembershipEmailActors :many
SELECT u.id,lower(u.email)::text AS email FROM "user" u
WHERE lower(u.email)=ANY(sqlc.arg(emails)::text[]) AND actor_active(u.id);

-- name: MembershipDomainOrganizations :many
-- The same verified-domain predicate for a named join and registration.
SELECT o.id FROM "user" u JOIN organization o ON lower(o.domain)=lower(split_part(u.email,'@',2))
JOIN attribute_type t ON t.namespace='core' AND t.name='org_settings'
LEFT JOIN entity_attribute a ON a.entity_id=o.id AND a.attribute_type_id=t.id
WHERE u.id=sqlc.arg(actor)::uuid AND u.email_verified AND split_part(u.email,'@',2)<>''
 AND o.verification_state='manually_verified' AND o.status='active'
 AND COALESCE(a.value->'allow_domain_join',t.value_schema#>'{properties,allow_domain_join,default}')='true'::jsonb
 AND (sqlc.narg(organizations)::uuid[] IS NULL OR o.id=ANY(sqlc.narg(organizations)::uuid[]))
ORDER BY o.id;

-- name: MembershipServiceRoleEligible :one
-- A service actor or a user with the registered service marker.
SELECT (e.entity_type='service_actor' OR EXISTS(SELECT FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id AND t.namespace='core' AND t.name='service_profile'
 WHERE a.entity_id=e.id AND a.value='true'::jsonb))::boolean AS eligible
FROM entity e WHERE e.id=sqlc.arg(actor)::uuid;

-- name: MembershipInviteTargets :many
-- One row per addressed actor or e-mail: the facts the invite outcomes read; the outcomes are Go. A platform invitation is
-- open in its machine's declared initial state; NULL is the pre-machine row until
-- the corresponding rule rows exist.
WITH targets AS (
 SELECT a.position::integer AS position,a.actor,NULL::text AS email
 FROM unnest(sqlc.arg(actors)::uuid[]) WITH ORDINALITY a(actor,position)
 UNION ALL
 SELECT (cardinality(sqlc.arg(actors)::uuid[])+m.position)::integer,NULL::uuid,m.email
 FROM unnest(sqlc.arg(emails)::text[]) WITH ORDINALITY m(email,position)
)
SELECT t.position,
 COALESCE(e.entity_type::text,'')::text AS actor_type,
 (t.actor IS NULL OR COALESCE(cfg.is_actor AND actor_active(t.actor),false))::boolean AS active,
 EXISTS(SELECT FROM credential c WHERE c.actor_id=t.actor AND c.resource_id=sqlc.arg(resource)::uuid
   AND c.role::text=sqlc.arg(entry_role)::text AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()))::boolean AS member,
 EXISTS(SELECT FROM credential c WHERE c.actor_id=t.actor AND c.resource_id=sqlc.arg(parent)::uuid
   AND c.role::text=sqlc.arg(entry_role)::text AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()))::boolean AS parent_member,
 EXISTS(SELECT FROM membership_request r JOIN entity re ON re.id=r.id
   WHERE re.parent_id=sqlc.arg(resource)::uuid AND (
    (r.kind='membership_invitation' AND r.state IN ('invited','accepting') AND (r.actor_id=t.actor OR (t.actor IS NULL AND r.actor_id IS NULL AND r.email=t.email)))
    OR (r.kind='platform_invitation' AND r.state='invited' AND t.actor IS NULL AND r.email=t.email
     AND (r.expires_at IS NULL OR r.expires_at>transaction_timestamp()))))::boolean AS invited,
 EXISTS(SELECT FROM membership_request r JOIN entity re ON re.id=r.id
   WHERE re.parent_id=sqlc.arg(resource)::uuid AND r.actor_id=t.actor
   AND r.kind='membership_application' AND r.state IN ('new','approving'))::boolean AS applied,
 COALESCE((SELECT COALESCE(a.value#>>'{membership,allow_space_invitations}',
   at.value_schema#>>'{properties,membership,properties,allow_space_invitations,default}')::boolean FROM attribute_type at
   LEFT JOIN entity_attribute a ON a.attribute_type_id=at.id AND a.entity_id=t.actor
   WHERE at.namespace='core' AND at.name='org_settings'),false)::boolean AS accepts_space_invitations,
 EXISTS(SELECT FROM credential c WHERE c.resource_id=t.actor AND c.role::text='admin' AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()))::boolean AS has_admin,
 EXISTS(SELECT FROM space s WHERE s.id=sqlc.arg(resource)::uuid AND s.account_id=e.parent_id)::boolean AS same_account
FROM targets t LEFT JOIN entity e ON e.id=t.actor LEFT JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
ORDER BY t.position;

-- name: MembershipInviteRules :many
-- The winning declaration of each (actor type, role) on the resource and its current held-plus-pending usage.
WITH requested AS MATERIALIZED (
 SELECT t.actor_type,r.role FROM unnest(sqlc.arg(actor_types)::text[]) t(actor_type) CROSS JOIN unnest(sqlc.arg(roles)::text[]) r(role)
), rules AS MATERIALIZED (
 SELECT (k.demand).role AS requested_role,((k.demand).actor_type).entity_type AS actor_type,k.admits,(k.policy).entry_modes AS entry_modes,
  (k.policy).max_holders::integer AS max_holders,(k.policy).invitation_capacity_outcome AS invitation_capacity_outcome,
  (k.policy).invitation_target_binding AS invitation_target_binding,(k.policy).direct_grant_new_holder AS direct_grant_new_holder,
  (k.policy).count_scope AS count_scope
 FROM authz_credential_role_selection(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,r.role::public.authz_credential_role,
   ROW('exact',r.actor_type::public.authz_entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM requested r),false) AS k(demand,policy,admits)
)
SELECT r.actor_type::text AS actor_type,r.role::text AS role,
 (k.requested_role IS NOT NULL AND 'invite'=ANY(k.entry_modes) AND k.admits)::boolean AS invitable,
 k.max_holders,COALESCE(k.invitation_capacity_outcome::text,'')::text AS capacity_outcome,
 COALESCE(k.invitation_target_binding::text,'none')::text AS target_binding,
 COALESCE(k.direct_grant_new_holder::text,'never')::text AS direct_grant,
 (CASE WHEN k.max_holders IS NULL THEN 0 ELSE membership_role_usage(res.id,r.role::public.authz_credential_role,
   r.actor_type::public.authz_entity_type,k.count_scope,true) END)::bigint AS usage
FROM requested r JOIN entity res ON res.id=sqlc.arg(resource)::uuid JOIN entity p ON p.id=res.parent_id
LEFT JOIN rules k ON k.requested_role::text=r.role AND k.actor_type::text=r.actor_type;

-- name: MembershipEntitled :one
-- A space plan entitlement held through an active plan assignment on the space.
SELECT EXISTS(SELECT FROM space_entitlements(sqlc.arg(space)::uuid) x WHERE x.entitlement=sqlc.arg(entitlement)::text)::boolean;

-- name: ClaimVerifiedEmailInvitations :many
-- Claim all matching invitations against one snapshot of the actor's verified address.
-- Each source stays addressed by email. Its state, claimed flag and evaluator fact move together.
-- Read original send attribution for those claimed IDs as a set.
WITH changed AS (
 UPDATE membership_request r SET state=edge.to_state,profile_created=true
 FROM "user" u,lifecycle_transition edge
 WHERE r.kind='platform_invitation'
  AND r.state='invited' AND r.actor_id IS NULL AND NOT r.profile_created
  AND (r.expires_at IS NULL OR r.expires_at>transaction_timestamp())
  AND u.id=sqlc.arg(actor)::uuid AND u.email_verified AND actor_active(u.id) AND r.email=lower(u.email)
  AND edge.kind=r.machine AND edge.from_state=r.state AND edge.event='CLAIM' AND edge.privilege IS NULL
 RETURNING r.id,r.state
), reflected AS (
 UPDATE entity_fact f SET value=ROW('string',NULL,NULL,c.state)::public.authz_scalar
 FROM changed c WHERE f.entity_id=c.id AND f.fact_id='lifecycle_state'
), claimed AS (
 UPDATE entity e SET updated_at=now() FROM changed c WHERE e.id=c.id RETURNING e.id
), offers AS (
 SELECT DISTINCT ON (a.correlation_id) a.correlation_id,a.initiator_id,a.initiator_role
 FROM audit_entry a
 WHERE a.correlation_id=ANY(ARRAY(SELECT id FROM claimed))
   AND a.category='organization_administration' AND a.action='send_platform_invitation' AND a.subject_id IS NULL
 ORDER BY a.correlation_id,a.created_at,a.id
)
SELECT claimed.id,offers.initiator_id,COALESCE(offers.initiator_role,'')::text AS initiator_role
FROM claimed LEFT JOIN offers ON offers.correlation_id=claimed.id;

-- name: SeedInvitationLanguage :exec
WITH written AS (
 INSERT INTO entity_attribute AS a (entity_id,attribute_type_id,value,updated_at,updated_by)
 SELECT sqlc.arg(actor)::uuid,t.id,jsonb_build_object('language',sqlc.arg(language)::text,'language_offer_answered',true),now(),sqlc.arg(author)::uuid
 FROM attribute_type t WHERE t.namespace='core' AND t.name='user_settings'
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=a.value || EXCLUDED.value,updated_at=now(),updated_by=EXCLUDED.updated_by
 WHERE a.value->>'language' IS NULL AND COALESCE((a.value->>'language_offer_answered')::boolean,false)=false
 RETURNING entity_id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT entity_id FROM written);

-- name: MembershipApplicationForm :one
-- The current form of a resource whose entry role admits the applying actor.
SELECT form.value,COALESCE((c.options->>'application_message_max_length')::integer,0)::integer AS message_max_length
FROM entity e
JOIN entity_type_config c ON c.entity_type=e.entity_type AND c.membership_entry_role IS NOT NULL
JOIN attribute_type t ON t.namespace='core' AND t.name='application_form' AND t.kind='section'
 AND e.entity_type=ANY(t.allowed_entity_types)
JOIN authz_credential_role_selection(ARRAY(
 SELECT ROW(e.id,c.membership_entry_role,ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
 FROM entity e JOIN entity_type_config c USING(entity_type) CROSS JOIN entity a
 WHERE e.id=sqlc.arg(resource)::uuid AND c.membership_entry_role IS NOT NULL AND a.id=sqlc.arg(actor)::uuid
),false) AS r(demand,policy,admits) ON r.admits
LEFT JOIN entity_attribute form ON form.entity_id=e.id AND form.attribute_type_id=t.id
WHERE e.id=sqlc.arg(resource)::uuid AND 'apply'=ANY((r.policy).entry_modes)
 AND (e.entity_type<>'organization' OR EXISTS(SELECT FROM attribute_type t
  LEFT JOIN entity_attribute a ON a.entity_id=e.id AND a.attribute_type_id=t.id
  WHERE t.namespace='core' AND t.name='org_settings'
   AND COALESCE(a.value->'allow_applications',t.value_schema#>'{properties,allow_applications,default}')='true'::jsonb));

-- name: CreateMembershipRequest :exec
SELECT create_membership_request(sqlc.arg(id)::uuid,sqlc.arg(resource)::uuid,sqlc.arg(kind)::public.authz_entity_kind,
 sqlc.narg(actor)::uuid,sqlc.narg(email)::text,sqlc.arg(roles)::text[]::public.authz_credential_role[],
 sqlc.narg(message)::text,sqlc.narg(answers)::jsonb,sqlc.narg(language)::text,sqlc.narg(author)::uuid,transaction_timestamp(),NULL,
 sqlc.narg(invited_to_parent)::boolean);

-- name: MembershipRequestRows :many
WITH viewer_accounts AS MATERIALIZED (
 SELECT account.id,account.parent_id FROM credential c JOIN entity account ON account.id=c.resource_id
 WHERE c.actor_id=sqlc.narg(viewer)::uuid AND c.role::public.authz_relation='admin' AND c.resource_type='account' AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp())
), viewer_addressees AS (
 SELECT parent_id AS id FROM viewer_accounts
 UNION
 -- Legacy roles.service.ts:223–242 and actor.lookup.service.ts:648–686 include the VCs those accounts host.
 SELECT vc.id FROM viewer_accounts account CROSS JOIN LATERAL (
  SELECT e.id FROM entity e WHERE e.parent_id=account.id AND e.entity_type='virtual_contributor' OFFSET 0
 ) vc
)
SELECT r.id,re.parent_id AS resource,res.entity_type::text AS resource_type,r.kind::text AS kind,
 COALESCE(r.state,'')::text AS state,r.actor_id,r.email,r.roles::text[] AS roles,
 r.invited_to_parent,COALESCE(re.created_by,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS created_by,r.withheld_roles,r.message,r.answers,r.language,r.profile_created,
 re.created_at,re.updated_at,r.decided_by,r.decided_at,
 COALESCE(r.expires_at<=transaction_timestamp(),false)::boolean AS expired
FROM (
 SELECT direct.* FROM membership_request direct WHERE direct.id=ANY(sqlc.narg(ids)::uuid[])
 UNION ALL
 -- The viewer's own, represented actor's, or verified-address pending rows. Fetch the records here, once.
 SELECT pending.* FROM (
  SELECT r.* FROM membership_request r
  WHERE r.actor_id=ANY(ARRAY(SELECT id FROM viewer_addressees)||sqlc.narg(viewer)::uuid)
  UNION ALL
  SELECT r.* FROM membership_request r WHERE r.actor_id IS NULL AND r.email=sqlc.narg(email)::text
 ) pending
 WHERE (pending.kind='membership_invitation' AND pending.state IN ('invited','accepting'))
  OR (pending.kind='membership_application' AND pending.state IN ('new','approving'))
) r JOIN entity re ON re.id=r.id JOIN entity res ON res.id=re.parent_id
ORDER BY re.created_at DESC,r.id DESC;

-- name: MembershipTransitions :many
-- The declared machines of the given request kinds, through the registry's lifecycle bindings: the edges a privilege
-- gates, the only ones a client event or the runner fires (one privilege per gate).
-- The claim handler alone fires platform_invitation's system CLAIM edge.
SELECT (b).entity_kind::text AS kind,t.from_state,t.event,t.to_state,t.privilege::text AS privilege
FROM entity_type_config c CROSS JOIN unnest(c.lifecycle_bindings) b JOIN lifecycle_transition t ON t.kind=(b).machine_kind
WHERE c.entity_type='membership_request' AND (b).state_column='state' AND (b).entity_kind::text=ANY(sqlc.arg(kinds)::text[])
 AND t.control='privilege'
ORDER BY 1,t.from_state,t.event;

-- name: SetMembershipRequestState :many
-- The state, its lifecycle_state fact and the entity update time change together, only from the state
-- the flow read: no row changed means the request moved meanwhile. An invitation held by an organization or a virtual
-- contributor lets that account's admins read its space while it is open (the invitation_account path), so a change of its
-- state is flagged with its space.
WITH request AS (
 UPDATE membership_request SET state=sqlc.arg(state)::text,
  profile_created=CASE WHEN kind='platform_invitation' THEN sqlc.arg(state)::text='archived' ELSE profile_created END,
  decided_by=COALESCE(sqlc.narg(decided_by)::uuid,decided_by),
  decided_at=CASE WHEN sqlc.narg(decided_by)::uuid IS NULL THEN decided_at ELSE transaction_timestamp() END,
  withheld_roles=COALESCE(sqlc.narg(withheld)::jsonb,withheld_roles)
 WHERE id=sqlc.arg(id)::uuid AND state=sqlc.arg(from_state)::text RETURNING id AS request_id,kind,actor_id
), fact AS (
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,sqlc.arg(state)::text)::public.authz_scalar
 WHERE entity_id IN (SELECT request_id FROM request) AND fact_id='lifecycle_state' RETURNING entity_id
)
UPDATE entity SET updated_at=now() FROM request r LEFT JOIN entity addressee ON addressee.id=r.actor_id
WHERE entity.id=r.request_id AND entity.id IN (SELECT entity_id FROM fact)
RETURNING entity.parent_id::uuid AS resource,
 COALESCE(r.kind='membership_invitation' AND addressee.entity_type IN ('organization','virtual_contributor'),false)::boolean AS account_invitation;

-- name: MembershipMissingAncestors :many
-- The combined join's missing placements, or the same path with labels for the join preview.
SELECT a.id::uuid AS id,(a.depth>0 AND h.id IS NULL)::boolean AS missing,
 COALESCE((policy.value).string_value='inherit' AND (optin.value).boolean_value,false)::boolean AS open,
 COALESCE(e.handle,'')::text AS handle,COALESCE(e.display_name,'')::text AS display_name
FROM (
 SELECT chain.id,chain.depth FROM entity_ancestors(sqlc.arg(resource)::uuid) chain(id,entity_type,depth)
 WHERE chain.entity_type='space' AND (sqlc.arg(include_path)::boolean OR chain.depth>0) OFFSET 0
) a
LEFT JOIN LATERAL (
 SELECT c.id FROM credential c WHERE c.resource_id=a.id AND c.actor_id=sqlc.arg(actor)::uuid
 AND c.role::public.authz_relation=sqlc.arg(entry_role)::text::public.authz_relation
 AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) LIMIT 1
) h ON true
LEFT JOIN entity_fact policy ON policy.entity_id=a.id AND policy.fact_id='parent_rights_policy'
LEFT JOIN entity_fact optin ON optin.entity_id=a.id AND optin.fact_id='subspace_invites'
LEFT JOIN LATERAL (
 SELECT er.handle,p.display_name FROM entity er LEFT JOIN profile p ON p.entity_id=er.id
 WHERE sqlc.arg(include_path)::boolean AND er.id=a.id OFFSET 0
) e ON true
WHERE sqlc.arg(include_path)::boolean OR h.id IS NULL
ORDER BY a.depth DESC;

-- name: HeldRoles :many
SELECT c.role::text AS role FROM credential c WHERE c.actor_id=sqlc.arg(actor)::uuid AND c.resource_id=sqlc.arg(resource)::uuid
 AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp());

-- name: MembershipJoinPreview :many
-- A direct-join preview shares one snapshot for the JOIN verdict, path and grant admission.
WITH admitted AS MATERIALIZED (
 SELECT a.target FROM public.authz_evaluate(
  ARRAY[ROW(sqlc.arg(resource)::uuid,'JOIN')::public.authz_demand],false) a(target,privilege,allowed,proofs)
 WHERE a.allowed LIMIT 1
), resource AS MATERIALIZED (
 SELECT e.id,cfg.membership_entry_role AS role,p.entity_type='space' AS subspace,
  EXISTS(SELECT FROM credential c WHERE c.actor_id=sqlc.arg(actor)::uuid AND c.resource_id=e.id
   AND c.role::public.authz_relation=cfg.membership_entry_role
   AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp())) AS member,
  EXISTS(SELECT FROM membership_request r JOIN entity re ON re.id=r.id
   WHERE re.parent_id=e.id AND r.actor_id=sqlc.arg(actor)::uuid
    AND r.kind='membership_invitation' AND r.state IN ('invited','accepting')) AS invited
 FROM admitted a JOIN entity e ON e.id=sqlc.arg(resource)::uuid JOIN entity p ON p.id=e.parent_id
 JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
 WHERE e.entity_type='space' AND cfg.membership_entry_role IS NOT NULL
), path AS MATERIALIZED (
 SELECT a.id AS space_id,a.depth,face.handle,face.display_name,
  (a.depth=0 OR (r.subspace AND held.id IS NULL)) AS placement
 FROM (SELECT * FROM resource WHERE NOT member AND NOT invited) r
 CROSS JOIN LATERAL public.entity_ancestors(r.id) a(id,entity_type,depth)
 JOIN LATERAL (
  SELECT e.handle,p.display_name FROM entity e LEFT JOIN profile p ON p.entity_id=e.id WHERE e.id=a.id OFFSET 0
 ) face ON true
 LEFT JOIN LATERAL (
  SELECT c.id FROM credential c WHERE c.resource_id=a.id AND c.actor_id=sqlc.arg(actor)::uuid
   AND c.role::public.authz_relation=r.role
   AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) LIMIT 1
 ) held ON a.depth>0 AND r.subspace
 WHERE a.entity_type='space'
), capacity AS MATERIALIZED (
 SELECT step.space_id,(k.policy).max_holders,
  CASE WHEN (k.policy).max_holders IS NULL THEN 0 ELSE membership_role_usage(
   step.space_id,(k.demand).role,((k.demand).actor_type).entity_type,(k.policy).count_scope,true,NULL,NULL) END AS usage
 FROM public.authz_credential_role_selection(ARRAY(
  SELECT ROW(s.space_id,r.role::text::public.authz_credential_role,
   ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM path s CROSS JOIN resource r CROSS JOIN entity a
  WHERE s.placement AND a.id=sqlc.arg(actor)::uuid AND actor_active(a.id)
 ),false,false) k(demand,policy,admits)
 JOIN path step ON step.space_id=(k.demand).resource
 WHERE k.admits AND (step.depth>0 OR 'join'=ANY((k.policy).entry_modes::text[]))
)
SELECT COALESCE(p.handle,'')::text AS handle,COALESCE(p.display_name,'')::text AS display_name,r.invited::boolean AS invited,
 COALESCE(p.placement,false)::boolean AS placement,(c.space_id IS NOT NULL)::boolean AS admits,
 COALESCE(c.max_holders,0)::integer AS max_holders,(c.max_holders IS NOT NULL)::boolean AS limited,
 COALESCE(c.usage,0)::bigint AS usage
FROM resource r LEFT JOIN path p ON true LEFT JOIN capacity c ON c.space_id=p.space_id
WHERE r.invited OR p.space_id IS NOT NULL ORDER BY p.depth DESC;

-- name: RoleCapacity :many
-- Resolve all placements together and count usage only for rules with a holder limit.
SELECT (k.demand).resource::uuid AS id,COALESCE((k.policy).max_holders,0)::integer AS max_holders,
 ((k.policy).max_holders IS NOT NULL)::boolean AS limited,
 (CASE WHEN (k.policy).max_holders IS NULL THEN 0 ELSE membership_role_usage((k.demand).resource,
  (k.demand).role,((k.demand).actor_type).entity_type,(k.policy).count_scope,true,NULL,sqlc.arg(request)::uuid) END)::bigint AS usage
FROM public.authz_credential_role_selection(ARRAY(
 SELECT ROW(p.resource,sqlc.arg(role)::text::public.authz_credential_role,
  ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
 FROM entity a CROSS JOIN unnest(sqlc.arg(resources)::uuid[]) p(resource)
 WHERE a.id=sqlc.arg(actor)::uuid AND actor_active(a.id)
),false,false) k
CROSS JOIN LATERAL (VALUES ((sqlc.arg(modes)::text[])[array_position(sqlc.arg(resources)::uuid[],(k.demand).resource)])) entry(mode)
WHERE k.admits AND (entry.mode='' OR entry.mode=ANY((k.policy).entry_modes::text[]));

-- name: MessageBudgets :many
-- The platform's budgets counting one message kind, interval class first, each by id;
-- NULL limit is unenforced.
SELECT b.key::text AS budget_id,(b.value->>'scope')::text AS scope,COALESCE((b.value->>'limit')::bigint,-1)::bigint AS budget_limit,
 (b.value#>>'{window,seconds}')::integer AS seconds,(b.value#>>'{window,kind}')::text AS window_kind,
 COALESCE((b.value#>>'{window,sentinel}')::timestamptz,'epoch'::timestamptz)::timestamptz AS sentinel
FROM entity_type_config c CROSS JOIN jsonb_each(c.options->'message_budgets') b
WHERE c.entity_type='platform' AND b.value->'counts_with' ? sqlc.arg(kind)::text
ORDER BY b.value#>>'{window,kind}'<>'min_interval',b.key;

-- name: MessageBudgetClock :one
SELECT clock_timestamp()::timestamptz AS now;

-- name: ClaimMessageInterval :execrows
-- A minimum-interval claim: inserted, or renewed only once the interval has elapsed (used stays 0).
INSERT INTO message_budget_usage(budget_id,scope_id,window_start,used,last_claim_at)
VALUES (sqlc.arg(budget_id)::text,sqlc.arg(scope_id)::uuid,sqlc.arg(sentinel)::timestamptz,0,sqlc.arg(now)::timestamptz)
ON CONFLICT (budget_id,scope_id) DO UPDATE SET last_claim_at=EXCLUDED.last_claim_at
WHERE message_budget_usage.last_claim_at<=EXCLUDED.last_claim_at-make_interval(secs=>sqlc.arg(seconds)::integer);

-- name: ClaimMessageBudget :execrows
-- One row per budget and scope: a claim in a newer window restarts the count in place (#412). A claim that read the
-- clock before a concurrent claim moved the window counts against the stored window, so no window passes its limit.
INSERT INTO message_budget_usage(budget_id,scope_id,window_start,used)
VALUES (sqlc.arg(budget_id)::text,sqlc.arg(scope_id)::uuid,sqlc.arg(window_start)::timestamptz,sqlc.arg(units)::bigint)
ON CONFLICT (budget_id,scope_id) DO UPDATE SET window_start=GREATEST(message_budget_usage.window_start,EXCLUDED.window_start),
 used=CASE WHEN message_budget_usage.window_start<EXCLUDED.window_start THEN 0 ELSE message_budget_usage.used END+EXCLUDED.used
WHERE CASE WHEN message_budget_usage.window_start<EXCLUDED.window_start THEN 0 ELSE message_budget_usage.used END
 +EXCLUDED.used<=sqlc.arg(budget_limit)::bigint;

-- name: MembershipRequestsPage :many
-- One round of requests(resource | actor), newest first after the cursor, at most span of them: the resource key keeps
-- READ on the resource, the actor key takes PLATFORM_USERS_ADMIN on the platform, asked first. The resource's requests
-- are read from its newest-first index and stopped at span; an actor's requests carry their creation time in another
-- table, so their round reads the actor's request keys after the cursor and keeps the first span. Under either key a
-- request is readable when it is served here (no offer, the asked or an open state) and its own READ and READ_META on its
-- resource (the face the request answers with) are allowed, so a request the viewer may not read never takes a slot;
-- membership_request.go reads rounds of first+1, then twice the last, until the page is full or a round returns fewer
-- requests than its span (#237). Offers are no request row here, so every state served is a RequestState value.
WITH gate AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM authz_evaluate(ARRAY(
   SELECT ROW(sqlc.narg(resource)::uuid,'READ')::public.authz_demand WHERE sqlc.narg(resource)::uuid IS NOT NULL
   UNION SELECT ROW(platform_id(),'PLATFORM_USERS_ADMIN')::public.authz_demand WHERE sqlc.narg(actor)::uuid IS NOT NULL
  ),false) d(target,privilege,allowed,proofs) WHERE d.allowed) AS admitted
), span AS MATERIALIZED (
 SELECT q.id,q.created_at,q.resource FROM (
  -- the resource's requests from its newest-first index (idx_entity_request_created), stopped at span; the walk compares
  -- the cursor behind the kind and the resource, so only that index can start there
  (SELECT re.id,re.created_at,re.parent_id AS resource FROM entity re
   WHERE re.entity_type='membership_request' AND re.parent_id=sqlc.narg(resource)::uuid
    AND (re.entity_type,re.parent_id,re.created_at,re.id)<('membership_request',sqlc.narg(resource)::uuid,
     COALESCE(sqlc.narg(after_created)::timestamptz,'infinity'),COALESCE(sqlc.narg(after_id)::uuid,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
   ORDER BY re.created_at DESC,re.id DESC LIMIT sqlc.arg(span)::integer)
  UNION
  (SELECT re.id,re.created_at,re.parent_id FROM membership_request r
   CROSS JOIN LATERAL (SELECT re.id,re.created_at,re.parent_id FROM entity re WHERE re.id=r.id OFFSET 0) re
   WHERE r.actor_id=sqlc.narg(actor)::uuid
    AND (re.created_at,re.id)<(COALESCE(sqlc.narg(after_created)::timestamptz,'infinity'),
     COALESCE(sqlc.narg(after_id)::uuid,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
   ORDER BY re.created_at DESC,re.id DESC LIMIT sqlc.arg(span)::integer)
 ) q WHERE (SELECT admitted FROM gate)
 ORDER BY q.created_at DESC,q.id DESC LIMIT sqlc.arg(span)::integer
), listed AS MATERIALIZED (
 -- the span's requests served here: no offer, the asked state or a state still open
 SELECT s.id,s.resource FROM span s JOIN LATERAL (SELECT kind,state FROM membership_request WHERE id=s.id OFFSET 0) r ON true
 WHERE r.kind<>'membership_offer' AND (sqlc.narg(state)::text IS NULL OR r.state=sqlc.narg(state)::text)
  AND (sqlc.narg(state)::text IS NOT NULL OR r.state NOT IN ('archived','cancelled'))
), decided AS MATERIALIZED (
 SELECT v.target,v.privilege FROM authz_evaluate(ARRAY(SELECT DISTINCT q.demand FROM listed s CROSS JOIN LATERAL (VALUES
   (ROW(s.id,'READ')::public.authz_demand),(ROW(s.resource,'READ_META')::public.authz_demand)) q(demand)),false)
  v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT gate.admitted::boolean AS admitted,s.id,s.created_at,
 (s.id IN (SELECT l.id FROM listed l) AND s.id IN (SELECT d.target FROM decided d WHERE d.privilege='READ')
  AND s.resource IN (SELECT d.target FROM decided d WHERE d.privilege='READ_META'))::boolean AS readable
FROM gate LEFT JOIN span s ON gate.admitted ORDER BY s.created_at DESC,s.id DESC;

-- name: MembershipRequestsTotal :one
-- requests' totalCount, run only when it is selected: every request of the key the rounds' rule makes readable,
-- cursor-free, in one evaluator call.
WITH requests AS MATERIALIZED (
 SELECT q.id,q.resource FROM (
  SELECT re.id,re.parent_id AS resource,r.kind,r.state FROM entity re JOIN membership_request r ON r.id=re.id
  WHERE re.entity_type='membership_request' AND re.parent_id=sqlc.narg(resource)::uuid
  UNION
  SELECT re.id,re.parent_id,r.kind,r.state FROM membership_request r JOIN entity re ON re.id=r.id WHERE r.actor_id=sqlc.narg(actor)::uuid
 ) q WHERE q.kind<>'membership_offer' AND (sqlc.narg(state)::text IS NULL OR q.state=sqlc.narg(state)::text)
  AND (sqlc.narg(state)::text IS NOT NULL OR q.state NOT IN ('archived','cancelled'))
), decided AS MATERIALIZED (
 SELECT v.target,v.privilege FROM authz_evaluate(ARRAY(SELECT DISTINCT q.demand FROM requests r CROSS JOIN LATERAL (VALUES
   (ROW(r.id,'READ')::public.authz_demand),(ROW(r.resource,'READ_META')::public.authz_demand)) q(demand)),false)
  v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT count(*)::int AS total FROM requests r
WHERE r.id IN (SELECT d.target FROM decided d WHERE d.privilege='READ')
 AND r.resource IN (SELECT d.target FROM decided d WHERE d.privilege='READ_META');

-- name: MembershipJoiningSpaces :many
-- Each request's space chain, root first, with what the addressed actor would join: the resource, and its missing
-- ancestors when the invitation joins the parent (RS-D03: names and routes without a READ filter).
WITH RECURSIVE requests AS MATERIALIZED (
 SELECT r.id,r.actor_id,r.invited_to_parent,res.id AS resource,res.parent_id,res.entity_type,res.handle,cfg.membership_entry_role
 FROM membership_request r JOIN entity re ON re.id=r.id JOIN entity res ON res.id=re.parent_id
 JOIN entity_type_config cfg ON cfg.entity_type=res.entity_type WHERE r.id=ANY(sqlc.arg(ids)::uuid[])
), ancestry(request,id,parent_id,entity_type,handle,depth) AS (
 SELECT r.id,r.resource,r.parent_id,r.entity_type,r.handle,0 FROM requests r
 UNION ALL
 SELECT a.request,p.id,p.parent_id,p.entity_type,p.handle,a.depth+1 FROM ancestry a
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id,e.entity_type,e.handle FROM entity e WHERE e.id=a.parent_id OFFSET 0) p
 WHERE a.parent_id<>a.id
), spaces AS MATERIALIZED (
 SELECT a.request,a.id,a.handle,a.depth FROM ancestry a WHERE a.entity_type='space'
), names AS (
 SELECT p.entity_id,p.display_name FROM profile p WHERE p.entity_id=ANY(ARRAY(SELECT DISTINCT s.id FROM spaces s))
)
SELECT a.request::uuid AS request,a.id::uuid AS space,COALESCE(a.handle,'')::text AS handle,p.display_name::text AS display_name,
 (a.depth=0 OR (COALESCE(r.invited_to_parent,false) AND NOT EXISTS(SELECT FROM credential c WHERE c.actor_id=r.actor_id
   AND c.resource_id=a.id AND c.role::public.authz_relation=r.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()))))::boolean AS joining
FROM spaces a JOIN requests r ON r.id=a.request JOIN names p ON p.entity_id=a.id
ORDER BY a.request,a.depth DESC;

-- name: MembershipInviteDirectory :many
-- Active actors of the given principal-capable kinds (the caller's registry) an invitation to the role admits (an invitee
-- answers as itself, so a kind that cannot act, such as an account, is never listed), not yet holding the resource's entry role, by name
-- after the cursor, with the facts their invite outcomes read; the outcome and the face verdict decide the listing.
-- Promoted actors first (legacy library.service.ts:65-72 at 77fb57b60), then by name.
WITH target AS MATERIALIZED (
 SELECT e.id,e.parent_id,p.entity_type AS parent_type,s.account_id,org.id AS settings_type,org.default_value
 FROM entity e
 JOIN LATERAL (SELECT entity_type FROM entity WHERE id=e.parent_id OFFSET 0) p ON true
 LEFT JOIN LATERAL (SELECT account_id FROM space WHERE id=e.id OFFSET 0) s ON true
 LEFT JOIN LATERAL (
  SELECT id,value_schema#>>'{properties,membership,properties,allow_space_invitations,default}' AS default_value
  FROM attribute_type WHERE namespace='core' AND name='org_settings' OFFSET 0
 ) org ON true
 WHERE e.id=sqlc.arg(resource)::uuid
), roles AS MATERIALIZED (
 SELECT ((k.demand).actor_type).entity_type AS entity_type,k.policy AS rule,k.admits
 FROM authz_credential_role_selection(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,sqlc.arg(role)::text::public.authz_credential_role,
   ROW('exact',kind::public.authz_entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM unnest(sqlc.arg(actor_kinds)::text[]) kind),false) AS k(demand,policy,admits)
), candidates AS (
 -- Sorted on the reads the order needs; the activity and entry-role checks run only on the rows the page takes.
 SELECT e.id,e.entity_type,p.display_name,(f.entity_id IS NULL) AS unpromoted,
  t.id AS resource,t.parent_id,t.settings_type,t.default_value,COALESCE(t.account_id=e.parent_id,false) AS same_account
 FROM target t CROSS JOIN roles k
 JOIN LATERAL (SELECT id,entity_type,parent_id FROM entity e WHERE e.entity_type=k.entity_type OFFSET 0) e ON true
 JOIN LATERAL (SELECT display_name FROM profile p WHERE p.entity_id=e.id
  AND (sqlc.narg(terms)::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%') OFFSET 0) p ON true
 LEFT JOIN LATERAL (SELECT entity_id FROM entity_fact f WHERE f.entity_id=e.id AND f.fact_id='promote' AND (f.value).boolean_value OFFSET 0) f ON true
 WHERE 'invite'=ANY((k.rule).entry_modes) AND k.admits
  AND (f.entity_id IS NULL,p.display_name,e.id)>(COALESCE(sqlc.narg(after_unpromoted)::boolean,false),
   COALESCE(sqlc.narg(after_name)::text,''),COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'::uuid))
 ORDER BY unpromoted,p.display_name,e.id OFFSET 0
), page AS MATERIALIZED (
 SELECT c.id,c.entity_type,c.display_name,c.unpromoted,c.parent_id,c.settings_type,c.default_value,c.same_account
 FROM candidates c
 WHERE actor_active(c.id) AND NOT EXISTS(SELECT FROM credential m WHERE m.actor_id=c.id AND m.resource_id=c.resource
  AND m.role::public.authz_relation=sqlc.arg(entry_role)::text::public.authz_relation
  AND (m.expires_at IS NULL OR m.expires_at>transaction_timestamp()))
 ORDER BY c.unpromoted,c.display_name,c.id LIMIT sqlc.arg(page_size)::integer

)
SELECT p.id,p.display_name::text AS display_name,p.unpromoted::boolean AS unpromoted,p.entity_type::text AS actor_type,
 (parent_member.actor_id IS NOT NULL)::boolean AS parent_member,
 COALESCE(pending.invited,false)::boolean AS invited,COALESCE(pending.applied,false)::boolean AS applied,
 COALESCE(COALESCE(setting.value#>>'{membership,allow_space_invitations}',p.default_value)::boolean,false)::boolean AS accepts_space_invitations,
 (admin.resource_id IS NOT NULL)::boolean AS has_admin,p.same_account::boolean AS same_account
FROM page p
-- each page row's own open requests on the resource, by the actor's key
LEFT JOIN LATERAL (
 SELECT bool_or(r.kind='membership_invitation') AS invited,bool_or(r.kind='membership_application') AS applied
 FROM membership_request r JOIN LATERAL (SELECT parent_id FROM entity re WHERE re.id=r.id OFFSET 0) re ON true
 WHERE r.actor_id=p.id AND re.parent_id=sqlc.arg(resource)::uuid
  AND ((r.kind='membership_invitation' AND r.state IN ('invited','accepting'))
    OR (r.kind='membership_application' AND r.state IN ('new','approving')))
) pending ON true
LEFT JOIN LATERAL (SELECT actor_id FROM credential c WHERE c.actor_id=p.id AND c.resource_id=p.parent_id
 AND c.role::public.authz_relation=sqlc.arg(entry_role)::text::public.authz_relation AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) OFFSET 0) parent_member ON true
LEFT JOIN LATERAL (SELECT value FROM entity_attribute a
 WHERE a.entity_id=p.id AND a.attribute_type_id=p.settings_type OFFSET 0) setting ON true
LEFT JOIN LATERAL (SELECT resource_id FROM credential c WHERE c.resource_id=p.id
 AND c.role::public.authz_relation='admin' AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) LIMIT 1) admin ON true
ORDER BY p.unpromoted,p.display_name,p.id;

-- name: ViewerOpenRequests :many
-- One newest open request per resource. A point page limits standing to its own resources and selects only its request fields.
-- The self-join's ancestor check is the same statement's second arm (join_parents): each parent and its ancestor spaces where the
-- viewer holds no live entry role, the spaces a self-join of any of its children would also join, top-down (join_depth), with the
-- viewer's own JOIN verdict on each. A document that asks the join and apply flags, the join preview and joinSpace pass the
-- parents; the standing read of a document that asks only the status or the request passes none, and the arm returns no row.
WITH scoped AS MATERIALIZED (
 -- the caller that holds the faces names their types (scope_types, parallel to scope_ids), so a key costs no lookup of its own
 SELECT s.id,(sqlc.narg(scope_types)::text[])[s.n]::text AS entity_type
 FROM unnest(COALESCE(sqlc.narg(scope_ids)::uuid[],ARRAY[sqlc.narg(scope_id)::uuid])) WITH ORDINALITY s(id,n)
 UNION SELECT e.parent_id,NULL::text FROM entity e WHERE e.id=sqlc.narg(scope_id)::uuid AND sqlc.arg(with_parent)::boolean
), opened AS MATERIALIZED (
 SELECT DISTINCT ON (re.parent_id) r.id,re.parent_id AS resource,r.kind::text AS kind,
  (CASE WHEN (re.parent_id=sqlc.narg(scope_id)::uuid OR re.parent_id=ANY(sqlc.narg(scope_ids)::uuid[])) AND 'state'=ANY(sqlc.arg(fields)::text[]) THEN r.state::text END)::text AS state,
  (CASE WHEN (re.parent_id=sqlc.narg(scope_id)::uuid OR re.parent_id=ANY(sqlc.narg(scope_ids)::uuid[])) AND 'message'=ANY(sqlc.arg(fields)::text[]) THEN r.message END)::text AS message,
  (CASE WHEN (re.parent_id=sqlc.narg(scope_id)::uuid OR re.parent_id=ANY(sqlc.narg(scope_ids)::uuid[])) AND 'createdAt'=ANY(sqlc.arg(fields)::text[]) THEN re.created_at END)::timestamptz AS created_at,
  (CASE WHEN (re.parent_id=sqlc.narg(scope_id)::uuid OR re.parent_id=ANY(sqlc.narg(scope_ids)::uuid[])) AND 'createdBy'=ANY(sqlc.arg(fields)::text[]) THEN re.created_by END)::uuid AS created_by,
  (CASE WHEN 'roles'=ANY(sqlc.arg(fields)::text[]) THEN r.roles::text[] END)::text[] AS request_roles
 FROM membership_request r JOIN entity re ON re.id=r.id
 WHERE r.actor_id=sqlc.arg(viewer)::uuid AND ((r.kind='membership_invitation' AND r.state IN ('invited','accepting'))
  OR (r.kind='membership_application' AND r.state IN ('new','approving')))
 AND EXISTS(SELECT FROM scoped s WHERE s.id IS NULL OR s.id=re.parent_id)
 ORDER BY re.parent_id,re.created_at DESC,r.id DESC
), held AS MATERIALIZED (
 -- the roles the viewer holds on the scoped ids, once for all of them (only for a list of ids)
 SELECT c.resource_id,array_agg(c.role::text ORDER BY c.role::text) AS roles FROM credential c
 WHERE sqlc.narg(scope_ids)::uuid[] IS NOT NULL AND c.actor_id=sqlc.arg(viewer)::uuid AND c.resource_id=ANY(sqlc.narg(scope_ids)::uuid[])
  AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp())
 GROUP BY c.resource_id
), admitted AS MATERIALIZED (
 SELECT a.target,a.allowed
 FROM (SELECT array_agg(ROW(o.id,sqlc.narg(summary_privilege)::public.authz_privilege)::public.authz_demand) AS asks
  FROM opened o WHERE (o.resource=sqlc.narg(scope_id)::uuid OR o.resource=ANY(sqlc.narg(scope_ids)::uuid[])) AND sqlc.narg(summary_privilege)::public.authz_privilege IS NOT NULL HAVING count(*)>0) d
 CROSS JOIN LATERAL public.authz_evaluate(d.asks,false) a(target,privilege,allowed,proofs)
), missing AS MATERIALIZED (
 SELECT p.id::uuid AS parent,a.id::uuid AS ancestor,a.depth::int AS depth
 FROM unnest(COALESCE(sqlc.narg(join_parents)::uuid[],'{}'::uuid[])) p(id)
 CROSS JOIN LATERAL entity_ancestors(p.id) a(id,entity_type,depth)
 JOIN entity_type_config acfg ON acfg.entity_type=a.entity_type
 WHERE a.entity_type='space' AND NOT EXISTS (
  SELECT FROM credential c WHERE c.resource_id=a.id AND c.actor_id=sqlc.arg(viewer)::uuid
   AND c.role::public.authz_relation=acfg.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()))
), verdicts AS MATERIALIZED (
 SELECT v.target,v.allowed
 FROM public.authz_evaluate(ARRAY(SELECT DISTINCT ROW(m.ancestor,'JOIN'::public.authz_privilege)::public.authz_demand FROM missing m),false)
  v(target,privilege,allowed,proofs)
)
SELECT COALESCE(cfg.membership_entry_role::text,'')::text AS entry_role,o.id,COALESCE(o.resource,s.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS resource,COALESCE(o.kind,'')::text AS kind,
 COALESCE(a.allowed,false)::boolean AS readable,o.state,o.message,o.created_at,o.created_by,o.request_roles,
 COALESCE(h.roles,'{}')::text[] AS held_roles,
 NULL::uuid AS join_parent,NULL::uuid AS join_ancestor,NULL::boolean AS join_allowed,NULL::int AS join_depth
-- an id whose type the caller named has it from the caller; one it did not name has its type by key: a join let the NULL scope
-- plan a hash over the whole entity table
FROM scoped s LEFT JOIN LATERAL (
 SELECT e.entity_type FROM entity e WHERE e.id=s.id AND s.entity_type IS NULL
 UNION ALL SELECT s.entity_type::public.authz_entity_type WHERE s.entity_type IS NOT NULL OFFSET 0) e ON true
JOIN entity_type_config cfg ON cfg.entity_type=COALESCE(e.entity_type,'space')
LEFT JOIN held h ON h.resource_id=s.id
LEFT JOIN opened o ON s.id IS NULL OR s.id=o.resource LEFT JOIN admitted a ON a.target=o.id
UNION ALL
SELECT ''::text,NULL::uuid,'00000000-0000-0000-0000-000000000000'::uuid,''::text,false,NULL::text,NULL::text,NULL::timestamptz,NULL::uuid,
 NULL::text[],'{}'::text[],m.parent,m.ancestor,COALESCE(v.allowed,false)::boolean,m.depth
FROM missing m LEFT JOIN verdicts v ON v.target=m.ancestor
ORDER BY join_depth DESC NULLS LAST;
