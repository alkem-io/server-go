-- name: RoleChangeSubject :one
SELECT r.entity_type::text AS resource_type, t.entity_type::text AS target_type,
 (tc.is_actor AND public.actor_active(t.id))::boolean AS target_active,
 COALESCE(rc.direct_grant_existing_role::text,'')::text AS shortcut,
 COALESCE(rc.membership_entry_role::text,'')::text AS entry_role,
 ARRAY(SELECT a.id FROM entity a WHERE a.parent_id=r.id AND a.entity_type='account' AND r.entity_type='organization')::uuid[] AS accounts,
 (CASE WHEN r.entity_type='platform' THEN tc.options->'account_plan_by_platform_role' END)::jsonb AS account_plans,
 r.parent_id::uuid AS parent_id
FROM entity r JOIN entity_type_config rc ON rc.entity_type=r.entity_type
CROSS JOIN entity t JOIN entity_type_config tc ON tc.entity_type=t.entity_type
WHERE r.id=sqlc.arg(resource)::uuid AND t.id=sqlc.arg(target)::uuid;

-- name: RoleChangeRoles :many
-- One row per requested or held role: its winning declaration on the resource for the target's type.
WITH requested AS (
 SELECT u.label,min(u.n)::integer AS position FROM unnest(sqlc.arg(roles)::text[]) WITH ORDINALITY u(label,n) GROUP BY u.label
), held AS (
 SELECT c.role::text AS label,c.id,(c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) AS unexpired,
  (c.resource_id<>platform_id() OR public.actor_active(c.actor_id) AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp())) AS live
 FROM credential c WHERE c.actor_id=sqlc.arg(target)::uuid AND c.resource_id=sqlc.arg(resource)::uuid
), labels AS MATERIALIZED (SELECT label FROM requested UNION SELECT label FROM held WHERE live), rules AS (
 SELECT (k.demand).role AS requested_role,k.admits,(k.policy).grant_privilege AS grant_privilege,(k.policy).revoke_privilege AS revoke_privilege,
  (k.policy).requires_entry_role AS requires_entry_role,(k.policy).count_scope AS count_scope,(k.policy).max_holders::integer AS max_holders,
  (k.policy).holder_floor AS holder_floor,(k.policy).min_holders::integer AS min_holders,(k.policy).direct_grant_new_holder AS direct_grant_new_holder
 FROM authz_credential_role_selection(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,d.role,ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM labels l JOIN unnest(enum_range(NULL::public.authz_relation)) d(role) ON d.role::text=l.label
  CROSS JOIN entity a WHERE a.id=sqlc.arg(target)::uuid),false) AS k(demand,policy,admits)
)
SELECT l.label::text AS role, COALESCE(h.live,false)::boolean AS held, COALESCE(h.unexpired,false)::boolean AS unexpired, h.id AS credential, q.position AS position,
 (k.requested_role IS NOT NULL AND k.admits)::boolean AS declared,
 COALESCE(k.grant_privilege::text,'')::text AS grant_privilege,COALESCE(k.revoke_privilege::text,'')::text AS revoke_privilege,
 COALESCE(k.requires_entry_role::text,'')::text AS requires_entry_role,
 COALESCE(k.count_scope::text,'')::text AS count_scope, k.max_holders,
 -- the floor is checked by the caller; a parent-deferred floor is the parent's
 COALESCE(CASE WHEN k.holder_floor<>'deferred_parent'::public.authz_holder_floor THEN k.min_holders END,0)::integer AS min_holders,
 COALESCE(public.membership_direct_grant_placement_allowed(r.id,sqlc.arg(target)::uuid,k.direct_grant_new_holder),false)::boolean AS placement,
 -- T34 (was authz_role_caps_validate): a role counted across its actor types has one cap; declarations of one resource
 -- scope that count it across the role but disagree on the count scope or cap leave no cap to admit an addition by
 COALESCE(NOT EXISTS(SELECT FROM credential_allowed_role d WHERE d.resource_type=r.entity_type AND (d.resource_id IS NULL OR d.resource_id=r.id)
  AND d.role::text=l.label GROUP BY d.resource_id,d.parent_types
  HAVING bool_or(d.count_scope='role') AND count(DISTINCT ROW(d.count_scope,d.max_holders))>1),false)::boolean AS caps_agree
FROM labels l LEFT JOIN held h USING(label) LEFT JOIN requested q USING(label)
LEFT JOIN rules k ON k.requested_role::text=l.label
CROSS JOIN entity r JOIN entity p ON p.id=r.parent_id
WHERE r.id=sqlc.arg(resource)::uuid
ORDER BY q.position NULLS LAST,l.label;

-- name: RoleChangeCredentials :many
-- The target's credentials under the resource: the receipt's sources.
SELECT c.id, c.actor_id, c.role::text AS role
FROM credential c JOIN entity_subtree(sqlc.arg(resource)::uuid) s ON s.id=c.resource_id
WHERE c.actor_id=sqlc.arg(target)::uuid
ORDER BY c.id;

-- name: RevokeEntryDependents :many
-- Was trg_credential_entry_removal: once an actor no longer holds an entry role (the resource
-- type's revoke_dependents_roles) on a resource, its credentials on the same-type resources below go, and on the
-- resource the roles that require that entry role. The deleted ids are the intent's receipt and audit.
WITH lost AS MATERIALIZED (
 SELECT a.actor_id,r.id AS resource_id,r.entity_type,l.role::public.authz_relation AS role
 FROM unnest(sqlc.arg(actors)::uuid[]) WITH ORDINALITY a(actor_id,n) JOIN unnest(sqlc.arg(resources)::uuid[]) WITH ORDINALITY t(resource_id,n) USING(n)
 JOIN unnest(sqlc.arg(roles)::text[]) WITH ORDINALITY l(role,n) USING(n)
 JOIN entity r ON r.id=t.resource_id JOIN entity_type_config cfg ON cfg.entity_type=r.entity_type
 WHERE l.role::public.authz_relation=ANY(cfg.revoke_dependents_roles::public.authz_relation[])
  AND NOT EXISTS(SELECT FROM credential h WHERE h.actor_id=a.actor_id AND h.resource_id=r.id
   AND h.role::public.authz_relation=l.role::public.authz_relation)
), dependents AS MATERIALIZED (
 SELECT k.demand,(k.policy).requires_entry_role AS entry_role FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(c.resource_id,c.role,ROW('exact',c.actor_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM lost JOIN credential c ON c.actor_id=lost.actor_id AND c.resource_id=lost.resource_id
 ),false) AS k(demand,policy,admits)
), below AS MATERIALIZED (
 SELECT r.resource_id AS lost_id,subtree.id,subtree.depth FROM (SELECT DISTINCT resource_id,entity_type FROM lost) r
 CROSS JOIN LATERAL entity_subtree(r.resource_id) AS subtree(id,entity_type,depth) WHERE subtree.entity_type=r.entity_type
)
DELETE FROM credential c USING lost JOIN below ON below.lost_id=lost.resource_id
WHERE c.actor_id=lost.actor_id AND c.resource_id=below.id
 AND (below.depth>0 OR EXISTS(SELECT FROM dependents d WHERE d.entry_role=lost.role
  AND d.demand=ROW(c.resource_id,c.role,ROW('exact',c.actor_type)::public.authz_actor_selector)::public.authz_credential_role_key))
RETURNING c.id,c.actor_id,c.resource_id,c.resource_type::text AS resource_type,c.role::text AS role;

-- name: OffererCanInvite :one
-- The offer's standing on an organization: the offering actor still holds INVITE on it (legacy role.set.service.ts:2582-2643).
SELECT EXISTS(
  SELECT FROM public.authz_holders(ARRAY[sqlc.arg(resource)::uuid],
         ARRAY['INVITE']::public.authz_privilege[],ARRAY['held']::public.authz_subject_match[],ARRAY[sqlc.arg(offerer)::uuid])
)::boolean AS can_invite;

-- name: RoleChangeActorFacts :many
SELECT e.id, e.entity_type::text AS actor_type, p.display_name::text AS display_name, e.handle
FROM entity e JOIN profile p ON p.entity_id=e.id
WHERE e.id=ANY(sqlc.arg(ids)::uuid[]);

-- name: DirectCandidates :many
-- One round of the actors setRoles could add the role to directly. Every direct grant needs a held entry role, the same
-- role on the parent, or a host account (placement same_account_at_root), so the sources are those holders and that
-- account's actors. The caller has read the role's declarations on the resource (RoleGrantPrivileges), so the role name
-- is a role. The order is promoted first, then display name (byte order) and id; a source's promote fact and name sit in
-- other tables than the source, so a round reads the sources' keys after the cursor and keeps the first page_limit of
-- them. Each kept actor's checks run for the round only: eligible marks the ones setRoles would accept from this caller
-- (allowed: the grant privileges the caller holds). membership_roles.go reads rounds until the page is full or a round
-- returns fewer actors than its span (alkem-io/server-go#237).
WITH resource AS MATERIALIZED (
 SELECT r.id,r.parent_id,s.account_id,rc.direct_grant_existing_role
 FROM entity r JOIN entity_type_config rc ON rc.entity_type=r.entity_type LEFT JOIN space s ON s.id=r.id
 WHERE r.id=sqlc.arg(resource)::uuid
), span AS MATERIALIZED (
 SELECT a.id,a.entity_type,a.display_name,a.unpromoted FROM (
  SELECT a.id,a.entity_type,COALESCE(p.display_name,'') AS display_name,f.promoted IS NULL AS unpromoted
  FROM (SELECT c.actor_id AS id FROM credential c JOIN resource r ON c.resource_id IN (r.id,r.parent_id)
    UNION SELECT e.id FROM entity e JOIN resource r ON e.parent_id=r.account_id) s
  CROSS JOIN LATERAL (SELECT a.id,a.entity_type FROM entity a
   WHERE a.id=s.id AND a.entity_type=ANY(sqlc.arg(actor_kinds)::public.authz_entity_type[]) OFFSET 0) a
  LEFT JOIN LATERAL (SELECT display_name FROM profile WHERE entity_id=a.id OFFSET 0) p ON true
  LEFT JOIN LATERAL (SELECT true AS promoted FROM entity_fact f WHERE f.entity_id=a.id AND f.fact_id='promote'
   AND (f.value).boolean_value LIMIT 1) f ON true
  WHERE (sqlc.narg(actor_type)::text IS NULL OR a.entity_type::text=sqlc.narg(actor_type)::text)
    AND (sqlc.narg(terms)::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%')) a
 WHERE sqlc.narg(after_id)::uuid IS NULL OR (a.unpromoted,a.display_name COLLATE "C",a.id)
   >(sqlc.narg(after_unpromoted)::boolean,sqlc.narg(after_name)::text COLLATE "C",sqlc.narg(after_id)::uuid)
 ORDER BY a.unpromoted,a.display_name COLLATE "C",a.id
 LIMIT sqlc.arg(page_limit)::int
), rules AS MATERIALIZED (
 -- the rule of each kind in the span, as parallel arrays: a candidate finds its kind's rule by position, as a join of the
 -- rules and the span would read the rules again for each candidate
 SELECT array_agg(((k.demand).actor_type).entity_type) AS kinds,array_agg(k.policy) AS policies
 FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(sqlc.arg(resource)::uuid,sqlc.arg(role)::text::public.authz_credential_role,
   ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM span a
 ),false) AS k(demand,policy,admits)
 WHERE k.admits AND (k.policy).grant_privilege::text=ANY(sqlc.arg(allowed)::text[])
)
SELECT o.id,o.display_name,o.unpromoted::boolean AS unpromoted,
 (q.pos IS NOT NULL AND public.actor_active(o.id)
  AND (public.membership_direct_grant_placement_allowed(sqlc.arg(resource)::uuid,o.id,(q.k).direct_grant_new_holder)
   OR EXISTS(SELECT FROM credential c WHERE c.actor_id=o.id AND c.resource_id=sqlc.arg(resource)::uuid
    AND c.role::public.authz_relation=(SELECT direct_grant_existing_role FROM resource)::public.authz_relation))
  AND ((q.k).requires_entry_role IS NULL OR EXISTS(SELECT FROM credential c
    WHERE c.actor_id=o.id AND c.resource_id=sqlc.arg(resource)::uuid AND c.role::public.authz_relation=(q.k).requires_entry_role))
  AND (NOT (q.k).requires_same_role_in_parent OR EXISTS(SELECT FROM credential c
    WHERE c.actor_id=o.id AND c.resource_id=(SELECT parent_id FROM resource) AND c.role::public.authz_relation=(q.k).role::public.authz_relation))
  AND NOT EXISTS(SELECT FROM credential c WHERE c.actor_id=o.id AND c.resource_id=sqlc.arg(resource)::uuid
   AND c.role::public.authz_relation=(q.k).role::public.authz_relation))::boolean AS eligible
FROM span o CROSS JOIN LATERAL (SELECT array_position((SELECT kinds FROM rules),o.entity_type) AS pos,
 (SELECT policies FROM rules)[array_position((SELECT kinds FROM rules),o.entity_type)] AS k) q
ORDER BY o.unpromoted,o.display_name COLLATE "C",o.id;

-- name: RoleGrantPrivileges :many
-- The picker's gate: the grant privileges the role's declarations on the resource name, read even for an empty picker.
-- The role name is matched against the enum's labels, so an unknown one finds none, and the declarations for the resource's
-- type are read by key: the type-wide ones (no resource) and the ones naming the resource.
SELECT DISTINCT d.grant_privilege::text AS grant_privilege
FROM entity r CROSS JOIN LATERAL (
 SELECT d.grant_privilege FROM credential_allowed_role d WHERE d.resource_type=r.entity_type AND d.resource_id IS NULL
  AND d.role::public.authz_relation=(SELECT l FROM unnest(enum_range(NULL::public.authz_relation)) l WHERE l::text=sqlc.arg(role)::text)
 UNION ALL
 SELECT d.grant_privilege FROM credential_allowed_role d WHERE d.resource_type=r.entity_type AND d.resource_id=r.id
  AND d.role::public.authz_relation=(SELECT l FROM unnest(enum_range(NULL::public.authz_relation)) l WHERE l::text=sqlc.arg(role)::text)
 OFFSET 0) d
WHERE r.id=sqlc.arg(resource)::uuid;

-- name: DropUnreadableOrganizationNotices :exec
-- The target's stored organisation admin notices (source_privilege GRANT) go once it no longer holds GRANT on the
-- organisation, the rule that hides them at read time (#24).
-- The three types are read once by kind, so the delete reads only the target's notices of those types.
DELETE FROM notification n
WHERE n.recipient_id=sqlc.arg(actor)::uuid AND n.type_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.kind='notification' AND t.options->>'source_privilege'='GRANT'))
  AND n.payload#>'{refs,organizations}' ? sqlc.arg(organization)::uuid::text
  AND NOT (SELECT v.allowed FROM authz_native_check(authz_subject_of(sqlc.arg(actor)::uuid,sqlc.arg(actor)::uuid),
           ARRAY[ROW(sqlc.arg(organization)::uuid,'GRANT'::authz_privilege)::authz_demand],false) v);
