-- name: ReadActorAdmission :many
-- A session that needs a second-factor rule reads it only after the same statement admits its actor. The binding is
-- read by its key for the sign-in cutoffs only; the actor is the session's.
WITH admitted AS MATERIALIZED (
  SELECT sqlc.arg(actor_id)::uuid AS actor_id
  WHERE CASE
    WHEN NOT sqlc.arg(verify_actor)::boolean THEN true
    WHEN sqlc.narg(authentication_id)::uuid IS NULL OR EXISTS (
      SELECT FROM identity_binding b
      WHERE b.provider='kratos' AND b.external_id=sqlc.narg(authentication_id)::uuid::text AND b.state<>'deleted'
        AND b.actor_id=sqlc.arg(actor_id)::uuid
        AND (b.sessions_not_before IS NULL
          OR sqlc.narg(issued_at_seconds)::bigint>floor(EXTRACT(epoch FROM b.sessions_not_before)))
        AND (b.platform_sessions_not_before IS NULL
          OR sqlc.narg(signed_in_at)::timestamptz>b.platform_sessions_not_before)
    ) THEN sqlc.arg(actor_id)::uuid<>'00000000-0000-0000-0000-000000000008'::uuid AND actor_active(sqlc.arg(actor_id)::uuid)
    ELSE false
  END
), declared AS MATERIALIZED (
  SELECT id, allowed_entity_types, options->'second_factor_roles' AS roles,
    COALESCE((value_schema#>>'{properties,security,properties,second_factor_required,default}')::boolean,false)::boolean AS default_required
  FROM attribute_type
  WHERE namespace='core' AND name IN ('platform_settings','org_settings')
    AND sqlc.arg(read_rules)::boolean AND EXISTS (SELECT FROM admitted)
), held AS MATERIALIZED (
  SELECT c.resource_id,c.resource_type,c.role
  FROM admitted a CROSS JOIN LATERAL (
    SELECT resource_id,resource_type,role FROM credential
    WHERE actor_id=a.actor_id AND (expires_at IS NULL OR expires_at>now()) AND sqlc.arg(read_rules)::boolean OFFSET 0
  ) c
), rules AS (
  SELECT target.resource_id, setting.value,target.default_required
  FROM (
    SELECT DISTINCT held.resource_id,declaration.id AS attribute_type_id,declaration.default_required
    FROM held
    JOIN declared declaration ON held.resource_type=ANY(declaration.allowed_entity_types)
      AND declaration.roles ? held.role::text
  ) target
  LEFT JOIN entity_attribute setting ON setting.attribute_type_id=target.attribute_type_id AND setting.entity_id=target.resource_id
  WHERE setting.entity_id IS NOT NULL OR (target.resource_id<>sqlc.arg(platform_id)::uuid AND target.default_required)
)
SELECT (r.resource_id IS NOT NULL)::boolean AS has_setting,
  COALESCE(r.resource_id=sqlc.arg(platform_id)::uuid,false)::boolean AS platform,
  r.value,COALESCE(r.default_required,false)::boolean AS default_required
FROM admitted a LEFT JOIN rules r ON true;

-- name: ReadLinkedAdmission :one
-- Admits the authentication's linked user in the statement that finds it and returns its projected address; no row
-- when the authentication is linked to no user.
-- An unknown sign-in instant does not pass a cutoff.
SELECT b.actor_id::uuid AS actor_id,u.email,u.email_verified,
  COALESCE((b.sessions_not_before IS NULL OR sqlc.narg(issued_at_seconds)::bigint>floor(EXTRACT(epoch FROM b.sessions_not_before)))
    AND (b.platform_sessions_not_before IS NULL OR sqlc.narg(signed_in_at)::timestamptz>b.platform_sessions_not_before)
    AND b.actor_id<>'00000000-0000-0000-0000-000000000008'::uuid AND actor_active(b.actor_id),false)::boolean AS admitted
FROM identity_binding b JOIN "user" u ON u.id=b.actor_id
WHERE b.provider='kratos' AND b.external_id=sqlc.arg(authentication_id)::uuid::text AND b.state<>'deleted';

-- name: GrantCredential :one
WITH granted AS (
 INSERT INTO credential (actor_id, role, resource_id, issued_by, granted_via, expires_at)
 VALUES (sqlc.arg(actor_id)::uuid, sqlc.arg(role)::public.authz_credential_role,
         sqlc.arg(resource_id)::uuid, sqlc.narg(issued_by)::uuid, sqlc.narg(granted_via)::uuid, sqlc.narg(expires_at)::timestamptz)
 ON CONFLICT (actor_id, role, resource_id) DO UPDATE -- an expired credential is renewed; a live one returns no row
 SET expires_at=EXCLUDED.expires_at, issued_by=EXCLUDED.issued_by, granted_via=EXCLUDED.granted_via
 WHERE credential.expires_at<=now()
 RETURNING id, actor_id, actor_type, role::public.authz_relation AS role, resource_id, resource_type::text AS resource_type, issued_by, expires_at, created_at
), agency AS MATERIALIZED (
 -- The roles through which a user holds another holder's grants: those that act for it (credential_allowed_role.acts_for).
 SELECT r.resource_type, r.role::public.authz_relation AS role FROM credential_allowed_role r
 WHERE r.acts_for AND r.resource_type = ANY(ARRAY(SELECT g.actor_type FROM granted g WHERE g.actor_type <> 'user'))
), notified AS MATERIALIZED (
 -- A user's grant wakes that user's syncs; another holder's wakes the syncs of the users who hold a role acting for it.
 SELECT pg_notify('native_stream', g.actor_id::text) FROM granted g WHERE g.actor_type = 'user'
 UNION ALL
 SELECT pg_notify('native_stream', h.actor_id::text) FROM granted g
 JOIN credential h ON h.resource_id = g.actor_id AND h.actor_type = 'user' AND (h.expires_at IS NULL OR h.expires_at > now())
 WHERE g.actor_type <> 'user' AND (h.resource_type, h.role::public.authz_relation) IN (SELECT a.resource_type, a.role FROM agency a)
)
SELECT id, actor_id, role, resource_id, resource_type, issued_by, expires_at, created_at FROM granted
OFFSET (SELECT count(*) * 0 FROM notified);

-- name: RevokeCredentials :many
WITH by_id AS (
 DELETE FROM credential WHERE id=ANY(sqlc.arg(ids)::uuid[])
 RETURNING id,actor_id,actor_type,resource_id,resource_type::text AS resource_type,role::text AS role
), by_source AS (
 DELETE FROM credential
 WHERE granted_via=sqlc.narg(granted_via)::uuid AND NOT COALESCE(id=ANY(sqlc.arg(ids)::uuid[]),false)
 RETURNING id,actor_id,actor_type,resource_id,resource_type::text AS resource_type,role::text AS role
), removed AS (
 SELECT by_id.*,NULL::uuid AS offer_target FROM by_id
 UNION ALL
 SELECT by_source.*,offer.parent_id AS offer_target FROM by_source
 LEFT JOIN entity offer ON offer.id=sqlc.narg(granted_via)::uuid AND offer.entity_type='membership_request'
)
SELECT id,actor_id,resource_id,resource_type,role,offer_target,actor_type::text AS actor_type FROM removed;

-- name: RevokeCredentialsByID :exec
-- Delete known credential IDs without looking up a grant source.
DELETE FROM credential WHERE id=ANY(sqlc.arg(ids)::uuid[]);

-- name: SubspaceParents :many
-- The parent of each of the given spaces: where an admin credential was written or removed on a space whose parent the caller
-- has not read, the inviter step reads it here, for admin credentials only.
SELECT e.id::uuid AS id,e.parent_id::uuid AS parent_id FROM entity e
WHERE e.id=ANY(sqlc.arg(ids)::uuid[]) AND e.entity_type='space';

-- name: SubspaceAdminParents :many
-- The admins of a space that sits under a space, with that parent: the pairs a move leaves behind.
SELECT c.actor_id::uuid AS actor_id,s.parent_id::uuid AS parent_id
FROM credential c JOIN entity s ON s.id=c.resource_id AND s.entity_type='space'
JOIN entity p ON p.id=s.parent_id AND p.entity_type='space'
WHERE c.resource_id=sqlc.arg(space)::uuid AND c.role::public.authz_relation='admin';

-- name: SubspaceInviterChanges :many
-- For each (actor, parent space): the inviter credential the actor holds on the parent, and whether the actor is admin of a
-- child space of it, with that admin credential's issuer, expiry and source for a new inviter credential. The admin and inviter
-- credentials are read as keyed sets, once, for all the distinct pairs a creation or a change collected; an admin of a child
-- counts only where the parent is a space.
WITH pairs AS MATERIALIZED (
 SELECT a.actor_id,p.parent_id
 FROM unnest(sqlc.arg(actors)::uuid[]) WITH ORDINALITY AS a(actor_id,n) JOIN unnest(sqlc.arg(parents)::uuid[]) WITH ORDINALITY AS p(parent_id,n) USING(n)
), admins AS MATERIALIZED (
 SELECT DISTINCT ON (c.actor_id,child.parent_id) c.actor_id,child.parent_id,c.issued_by,c.expires_at,c.granted_via
 FROM credential c JOIN entity child ON child.id=c.resource_id JOIN entity pe ON pe.id=child.parent_id AND pe.entity_type='space'
 WHERE c.actor_id=ANY(sqlc.arg(actors)::uuid[]) AND c.role::public.authz_relation='admin' AND c.resource_type='space'
  AND child.parent_id=ANY(sqlc.arg(parents)::uuid[]) AND (c.expires_at IS NULL OR c.expires_at>now())
 ORDER BY c.actor_id,child.parent_id,c.expires_at DESC NULLS FIRST,c.created_at,c.id
), held AS MATERIALIZED (
 SELECT i.actor_id,i.resource_id,i.id,i.expires_at,i.actor_type
 FROM credential i
 WHERE i.actor_id=ANY(sqlc.arg(actors)::uuid[]) AND i.role::public.authz_relation='inviter' AND i.resource_type='space'
  AND i.resource_id=ANY(sqlc.arg(parents)::uuid[])
)
SELECT pairs.actor_id::uuid AS actor_id,pairs.parent_id::uuid AS parent_id,
 (admins.expires_at IS NOT NULL AND (held.expires_at IS NULL OR admins.expires_at<held.expires_at))::boolean AS shortens,
 COALESCE(held.actor_type::text,'')::text AS inviter_type,
 COALESCE(held.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS inviter, -- the nil UUID when none is held
 (admins.actor_id IS NOT NULL)::boolean AS admin,admins.issued_by,admins.expires_at,admins.granted_via,
 (held.id IS NOT NULL AND held.expires_at IS DISTINCT FROM admins.expires_at)::boolean AS refresh
FROM pairs LEFT JOIN admins ON admins.actor_id=pairs.actor_id AND admins.parent_id=pairs.parent_id
LEFT JOIN held ON held.actor_id=pairs.actor_id AND held.resource_id=pairs.parent_id;

-- name: RefreshSubspaceInviter :exec
WITH refreshed AS (
 UPDATE credential SET issued_by=sqlc.narg(issued_by)::uuid,granted_via=sqlc.narg(granted_via)::uuid,
  expires_at=sqlc.narg(expires_at)::timestamptz
 WHERE id=sqlc.arg(id)::uuid RETURNING actor_id,actor_type
), agency AS MATERIALIZED ( -- as in GrantCredential: the roles that act for a non-user holder
 SELECT a.resource_type, a.role::public.authz_relation AS role FROM credential_allowed_role a
 WHERE a.acts_for AND a.resource_type = ANY(ARRAY(SELECT r.actor_type FROM refreshed r WHERE r.actor_type <> 'user'))
)
SELECT pg_notify('native_stream', r.actor_id::text) FROM refreshed r WHERE r.actor_type = 'user'
UNION ALL
SELECT pg_notify('native_stream', h.actor_id::text) FROM refreshed r
JOIN credential h ON h.resource_id = r.actor_id AND h.actor_type = 'user' AND (h.expires_at IS NULL OR h.expires_at > now())
WHERE r.actor_type <> 'user' AND (h.resource_type, h.role::public.authz_relation) IN (SELECT a.resource_type, a.role FROM agency a);

-- name: DecideAccess :many
-- The checked evaluator admits the binding even when no question uses a declared privilege.
WITH requested_privileges AS (
    SELECT array_agg(declared.privilege ORDER BY requested.ord) AS privileges
    FROM unnest(sqlc.arg(privileges)::text[]) WITH ORDINALITY AS requested(name, ord)
    LEFT JOIN unnest(enum_range(NULL::public.authz_privilege)) AS declared(privilege)
      ON declared.privilege::text = requested.name
), questions AS MATERIALIZED (
    SELECT t.target, t.ord AS target_ord,
        unnest(p.privileges) AS privilege, generate_subscripts(p.privileges, 1) AS privilege_ord
    FROM unnest(sqlc.arg(targets)::uuid[]) WITH ORDINALITY AS t(target, ord)
    CROSS JOIN requested_privileges p
), decisions AS MATERIALIZED (
    SELECT answer.target::uuid, answer.privilege::public.authz_privilege, answer.allowed::boolean
    FROM public.authz_evaluate(ARRAY(
        SELECT DISTINCT ROW(q.target, q.privilege)::public.authz_demand
        FROM questions q WHERE q.privilege IS NOT NULL
    ), false) AS answer(target, privilege, allowed, proofs)
)
SELECT (CASE WHEN q.privilege IS NULL THEN false ELSE d.allowed END)::boolean AS allowed
FROM questions q LEFT JOIN decisions d USING (target, privilege)
ORDER BY q.target_ord, q.privilege_ord
OFFSET (SELECT count(*) * 0 FROM decisions);
