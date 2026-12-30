-- Actor admin listing queries.
-- Kind admission and field disclosure share the listing's statement snapshot.
-- Explicit admin console pages use (created_at,id); existing filtered pages use (handle,id).

-- name: ActorDisplayNameConflict :one
SELECT EXISTS (
 SELECT FROM entity_type_config c
 JOIN entity e ON e.entity_type=c.entity_type
 JOIN profile p ON p.entity_id=e.id
 WHERE c.entity_type=sqlc.arg(actor_type)::public.authz_entity_type
  AND c.options ? 'unique_display_name'
  AND p.display_name=sqlc.arg(display_name)::text AND e.id<>sqlc.arg(actor_id)::uuid
)::boolean AS conflicting;

-- name: ListActorsAdmin :many
-- The admin listing, each listed kind admitted by its declared
-- admin_list_privilege. terms matches the display, first and last name; platform_role joins that role's live platform
-- credentials, admitted by its declared holders_read_privilege alone, in place of the kinds' admin list privileges;
-- listed and search visibility select agents. One evaluator call answers admission, another READ_USER_PII on each
-- windowed user. The transfer filter decides each candidate by TRANSFER_RESOURCE_ACCEPT on its account before paging, in
-- chunks of limit doubling until the page is full or the candidates end (actor_directory.sql's chunks), so a page of 20
-- stays 20 and only the span the page needs is decided. An email filter is
-- admitted by READ_USER_PII on every user the other filters cover, decided before the email match, so neither the
-- refusal nor the total depends on which addresses match. with_total (totalCount selected) counts the cursor-free matches,
-- under the transfer filter by every match's account verdict.
WITH RECURSIVE requested AS MATERIALIZED (
    SELECT r.entity_type,cfg.is_actor,cfg.admin_list_privilege,cfg.specialization_table
    FROM (SELECT DISTINCT unnest(sqlc.arg('types')::public.authz_entity_type[]) AS entity_type) r
    LEFT JOIN LATERAL (
        SELECT is_actor,admin_list_privilege,specialization_table FROM entity_type_config WHERE entity_type=r.entity_type OFFSET 0
    ) cfg ON true
), role_question AS MATERIALIZED (
    SELECT DISTINCT r.holders_read_privilege AS privilege FROM credential_allowed_role r
    WHERE r.resource_type='platform' AND r.resource_id IS NULL AND r.role::text=sqlc.narg('platform_role')::text
), candidates AS MATERIALIZED (
    SELECT e.id,e.entity_type,e.handle,e.created_at,p.display_name,p.tagline,p.description,u.email,
        o.verification_state, ag.kind::public.authz_entity_kind AS agent_kind, u.first_name,u.last_name,r.specialization_table,
        CASE WHEN sqlc.arg(oldest_first)::boolean THEN e.created_at ELSE 'epoch'::timestamptz END AS sort_created,
        CASE WHEN sqlc.arg(oldest_first)::boolean THEN '' ELSE e.handle END AS sort_handle
    FROM requested r
    CROSS JOIN LATERAL (
        SELECT id,entity_type,handle,created_at FROM entity WHERE entity_type=r.entity_type OFFSET 0
    ) e
    -- The exact total needs candidate keys. Only active filters need their details.
    LEFT JOIN LATERAL (
        SELECT display_name,tagline,description FROM profile WHERE entity_id=e.id
          AND (sqlc.narg('terms')::text IS NOT NULL OR NULLIF(sqlc.narg(name_or_email)::text,'') IS NOT NULL) LIMIT 1
    ) p ON true
    LEFT JOIN LATERAL (
        SELECT email,first_name,last_name,status FROM "user" WHERE r.specialization_table='user' AND id=e.id
          AND (sqlc.narg('terms')::text IS NOT NULL OR sqlc.narg('email')::text IS NOT NULL
            OR NULLIF(sqlc.narg(name_or_email)::text,'') IS NOT NULL OR sqlc.narg('status')::text IS NOT NULL) LIMIT 1
    ) u ON true
    LEFT JOIN LATERAL (
        SELECT verification_state,status FROM organization WHERE r.specialization_table='organization' AND id=e.id
          AND (sqlc.narg('verification')::text IS NOT NULL OR sqlc.narg('status')::text IS NOT NULL) LIMIT 1
    ) o ON true
    LEFT JOIN LATERAL (
        SELECT kind,status,listed,discovery_scope FROM agent WHERE r.specialization_table='agent' AND id=e.id
          AND (sqlc.narg('status')::text IS NOT NULL OR sqlc.narg('listed')::boolean IS NOT NULL
            OR sqlc.narg('discovery_scope')::text IS NOT NULL) LIMIT 1
    ) ag ON true
    WHERE (sqlc.narg('terms')::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg('terms')::text||'%'
           OR u.first_name ILIKE '%'||sqlc.narg('terms')::text||'%' OR u.last_name ILIKE '%'||sqlc.narg('terms')::text||'%')
      AND (sqlc.narg('verification')::text IS NULL OR o.verification_state = sqlc.narg('verification')::text)
      AND (sqlc.narg('status')::text IS NULL OR COALESCE(u.status, o.status, ag.status) = sqlc.narg('status')::text)
      AND (sqlc.narg('has_account')::boolean IS NULL
           OR EXISTS(SELECT FROM entity a WHERE a.parent_id=e.id AND a.id<>e.id AND a.entity_type='account')=sqlc.narg('has_account')::boolean)
      AND (sqlc.narg('platform_role')::text IS NULL OR EXISTS(SELECT FROM credential c WHERE c.actor_id=e.id
           AND c.resource_id=platform_id() AND c.role::text=sqlc.narg('platform_role')::text AND (c.expires_at IS NULL OR c.expires_at>now())))
      AND (sqlc.narg('listed')::boolean IS NULL OR ag.listed = sqlc.narg('listed')::boolean)
      AND (sqlc.narg('discovery_scope')::text IS NULL OR ag.discovery_scope::text = sqlc.narg('discovery_scope')::text)
), matched AS MATERIALIZED (
    SELECT c.* FROM candidates c
    WHERE (sqlc.narg('email')::text IS NULL OR c.email ILIKE '%'||sqlc.narg('email')::text||'%')
      AND (NULLIF(sqlc.narg(name_or_email)::text,'') IS NULL
        OR c.display_name ILIKE '%'||sqlc.narg(name_or_email)::text||'%'
        OR c.first_name ILIKE '%'||sqlc.narg(name_or_email)::text||'%'
        OR c.last_name ILIKE '%'||sqlc.narg(name_or_email)::text||'%'
        OR c.email ILIKE '%'||sqlc.narg(name_or_email)::text||'%')
), answers AS MATERIALIZED (
    SELECT result.* FROM public.authz_evaluate(ARRAY(
        SELECT ROW(d.target,d.privilege)::public.authz_demand FROM (
            SELECT platform_id() AS target,r.admin_list_privilege AS privilege
            FROM requested r WHERE r.is_actor AND r.admin_list_privilege IS NOT NULL AND sqlc.narg('platform_role')::text IS NULL
            UNION SELECT platform_id(),q.privilege FROM role_question q
            UNION SELECT c.id,'READ_USER_PII'::public.authz_privilege FROM candidates c
            WHERE (sqlc.narg('email')::text IS NOT NULL OR NULLIF(sqlc.narg(name_or_email)::text,'') IS NOT NULL)
              AND c.email IS NOT NULL
        ) d ORDER BY d.target,d.privilege
    ),false) AS result(target,privilege,allowed,proofs)
), admission AS MATERIALIZED (
    -- Enter the checked boundary even when no kinds or candidates remain.
    SELECT (SELECT count(*) FROM answers)>=0 AND NOT EXISTS (
        SELECT FROM requested r LEFT JOIN answers a ON a.target=platform_id() AND a.privilege=r.admin_list_privilege
        WHERE r.is_actor IS DISTINCT FROM true OR sqlc.narg('platform_role')::text IS NULL
          AND (r.admin_list_privilege IS NULL OR a.allowed IS DISTINCT FROM true)
    ) AND (sqlc.narg('platform_role')::text IS NULL OR EXISTS(SELECT FROM role_question q JOIN answers a
        ON a.target=platform_id() AND a.privilege=q.privilege AND a.allowed))
      AND (sqlc.narg('email')::text IS NULL AND NULLIF(sqlc.narg(name_or_email)::text,'') IS NULL
        OR NOT EXISTS(SELECT FROM candidates c WHERE c.email IS NOT NULL AND NOT EXISTS(
        SELECT FROM answers a WHERE a.target=c.id AND a.privilege='READ_USER_PII' AND a.allowed))) AS admitted
), ordered AS MATERIALIZED (
    -- the transfer filter's admitted matches after the cursor, in page order
    SELECT row_number() OVER (ORDER BY c.sort_created,c.sort_handle,c.id) AS pos,c.id FROM matched c CROSS JOIN admission a
    WHERE a.admitted AND sqlc.narg('can_accept_transfer')::boolean IS NOT NULL AND (sqlc.narg('after_handle')::text IS NULL
        OR sqlc.narg('after_id')::uuid IS NULL OR (c.sort_created,c.sort_handle,c.id) >
            (COALESCE(sqlc.narg(after_created)::timestamptz,'epoch'), sqlc.narg('after_handle')::text, sqlc.narg('after_id')::uuid))
), chunk(k,hi,found,pos) AS (
    -- the progress row (pos NULL) carries the decided span and the passing count; the passing matches ride beside it.
    -- A match passes when whether one of its accounts accepts the transfer is the asked answer (no account accepts none).
    SELECT 0,0::bigint,0::bigint,NULL::bigint
    UNION ALL
    SELECT w.k+1,w.hi+(sqlc.arg('limit')::int::bigint<<w.k),w.found+count(d.pos) OVER (),d.pos
    FROM chunk w CROSS JOIN LATERAL (
        SELECT NULL::bigint AS pos
        UNION ALL
        SELECT o.pos FROM ordered o LEFT JOIN (SELECT DISTINCT a.parent_id AS actor FROM public.authz_evaluate(ARRAY(
            SELECT ROW(n.id,'TRANSFER_RESOURCE_ACCEPT')::public.authz_demand FROM ordered m
            JOIN entity n ON n.parent_id=m.id AND n.id<>m.id AND n.entity_type='account'
            WHERE m.pos>w.hi AND m.pos<=w.hi+(sqlc.arg('limit')::int::bigint<<w.k)),false) v(target,privilege,allowed,proofs)
          JOIN entity a ON a.id=v.target WHERE v.allowed) x ON x.actor=o.id
        WHERE o.pos>w.hi AND o.pos<=w.hi+(sqlc.arg('limit')::int::bigint<<w.k)
          AND (x.actor IS NOT NULL)=sqlc.narg('can_accept_transfer')::boolean
    ) d
    WHERE w.pos IS NULL AND w.found<sqlc.arg('limit')::int AND w.hi<(SELECT count(*) FROM ordered)
), key_window AS MATERIALIZED (
    (SELECT c.* FROM matched c
    WHERE sqlc.narg('can_accept_transfer')::boolean IS NULL AND (sqlc.narg('after_handle')::text IS NULL
           OR sqlc.narg('after_id')::uuid IS NULL OR (c.sort_created,c.sort_handle,c.id) >
              (COALESCE(sqlc.narg(after_created)::timestamptz,'epoch'), sqlc.narg('after_handle')::text, sqlc.narg('after_id')::uuid))
    ORDER BY c.sort_created,c.sort_handle,c.id LIMIT sqlc.arg('limit')::int)
    UNION ALL
    (SELECT c.* FROM chunk w JOIN ordered o ON o.pos=w.pos JOIN matched c ON c.id=o.id
    WHERE sqlc.narg('can_accept_transfer')::boolean IS NOT NULL ORDER BY o.pos LIMIT sqlc.arg('limit')::int)
), windowed AS MATERIALIZED (
    SELECT w.*,COALESCE(w.email,u.email) AS window_email
    FROM key_window w
    LEFT JOIN LATERAL (
        SELECT email FROM "user" WHERE w.specialization_table='user' AND id=w.id AND w.email IS NULL LIMIT 1
    ) u ON true
), pii AS MATERIALIZED (
    SELECT v.target FROM public.authz_evaluate(ARRAY(
        SELECT ROW(w.id,'READ_USER_PII')::public.authz_demand FROM windowed w WHERE w.window_email IS NOT NULL ORDER BY w.id
    ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), page_keys AS MATERIALIZED (
    SELECT w.* FROM windowed w CROSS JOIN admission a WHERE a.admitted
    ORDER BY sort_created,sort_handle,id LIMIT sqlc.arg('limit')::int
), page AS MATERIALIZED (
    SELECT c.id,c.entity_type,c.handle,c.created_at,
        COALESCE(c.display_name,p.display_name) AS display_name,
        COALESCE(c.tagline,p.tagline) AS tagline,COALESCE(c.description,p.description) AS description,
        CASE WHEN c.id IN (SELECT target FROM pii) THEN c.window_email END::text AS email,
        COALESCE(c.verification_state,o.verification_state) AS verification_state,
        COALESCE(c.agent_kind,ag.kind::public.authz_entity_kind) AS agent_kind,c.sort_created,c.sort_handle
    FROM page_keys c
    LEFT JOIN LATERAL (
        SELECT display_name,tagline,description FROM profile WHERE entity_id=c.id AND c.display_name IS NULL LIMIT 1
    ) p ON true
    LEFT JOIN LATERAL (
        SELECT verification_state FROM organization WHERE c.specialization_table='organization' AND id=c.id
          AND c.verification_state IS NULL LIMIT 1
    ) o ON true
    LEFT JOIN LATERAL (
        SELECT kind FROM agent WHERE c.specialization_table='agent' AND id=c.id AND c.agent_kind IS NULL LIMIT 1
    ) ag ON true
), transfer_total AS MATERIALIZED (
    -- the transfer filter's total: every match's account verdict in one call, run only when with_total asks for it
    SELECT count(*) AS n FROM matched c LEFT JOIN (SELECT DISTINCT a.parent_id AS actor FROM public.authz_evaluate(ARRAY(
        SELECT ROW(n.id,'TRANSFER_RESOURCE_ACCEPT')::public.authz_demand FROM matched m
        JOIN entity n ON n.parent_id=m.id AND n.id<>m.id AND n.entity_type='account'),false) v(target,privilege,allowed,proofs)
      JOIN entity a ON a.id=v.target WHERE v.allowed) x ON x.actor=c.id
    WHERE (x.actor IS NOT NULL)=sqlc.narg('can_accept_transfer')::boolean
)
-- The control row distinguishes denied admission from an admitted empty page and carries the total, cursor-independent.
SELECT a.admitted,(CASE WHEN NOT a.admitted OR NOT sqlc.arg(with_total)::boolean THEN 0
  WHEN sqlc.narg('can_accept_transfer')::boolean IS NULL THEN (SELECT count(*) FROM matched)
  ELSE (SELECT n FROM transfer_total) END)::int AS total_count,
  p.id,p.entity_type,p.handle,p.created_at,p.display_name,p.tagline,p.description,p.email,p.verification_state,p.agent_kind
FROM admission a LEFT JOIN page p ON true ORDER BY p.sort_created,p.sort_handle,p.id;

-- name: LinkOwner :one
SELECT owner_entity_id FROM link WHERE id=sqlc.arg(id)::uuid;

-- name: WritableLinkRole :one
SELECT a.id FROM attribute_type a CROSS JOIN entity e
WHERE a.namespace='core.link_role' AND a.name=sqlc.arg(role)::text AND a.kind='link_role'
 AND (a.link_behavior).user_writable AND e.id=sqlc.arg(owner)::uuid
 AND (cardinality(a.allowed_entity_types)=0 OR e.entity_type=ANY(a.allowed_entity_types));

-- name: WritableLink :one
SELECT l.uri,l.file_id FROM link l JOIN attribute_type a ON a.id=l.role AND (a.link_behavior).user_writable
WHERE l.id=sqlc.arg(id)::uuid AND l.owner_entity_id=sqlc.arg(owner)::uuid;

-- name: CreateUserLink :one
WITH items AS MATERIALIZED (
 SELECT i.value->>'role' AS role,i.value->>'uri' AS uri,i.value->>'title' AS title,i.value->>'description' AS description,
  (i.value->>'file_id')::uuid AS file_id,(i.value->>'sort_order')::int AS sort_order,i.ordinality
 FROM jsonb_array_elements(sqlc.arg(links)::jsonb) WITH ORDINALITY AS i(value,ordinality)
), roles AS MATERIALIZED (
 SELECT a.id,a.name FROM attribute_type a CROSS JOIN entity e
 WHERE a.namespace='core.link_role' AND a.name=ANY(ARRAY(SELECT DISTINCT i.role FROM items i))
  AND a.kind='link_role' AND (a.link_behavior).user_writable
  AND e.id=sqlc.arg(owner)::uuid AND (cardinality(a.allowed_entity_types)=0 OR e.entity_type=ANY(a.allowed_entity_types))
), written AS (
 INSERT INTO link(owner_entity_id,role,uri,title,description,file_id,sort_order,created_by)
 SELECT sqlc.arg(owner)::uuid,a.id,i.uri,i.title,i.description,i.file_id,COALESCE(i.sort_order,0),sqlc.arg(author)::uuid
 FROM items i JOIN roles a ON a.name=i.role
 ORDER BY i.ordinality
 RETURNING owner_entity_id
), touched AS (
 UPDATE entity SET updated_at=now() WHERE id IN (SELECT owner_entity_id FROM written)
) SELECT count(*)::bigint FROM written;

-- name: UpdateUserLink :execrows
WITH written AS (
 UPDATE link SET role=sqlc.arg(role)::uuid,uri=sqlc.arg(uri)::text,
  title=sqlc.narg(title)::text,description=sqlc.narg(description)::text,file_id=sqlc.narg(file)::uuid,
  sort_order=COALESCE(sqlc.narg(sort_order)::integer,sort_order)
 WHERE id=sqlc.arg(id)::uuid AND owner_entity_id=sqlc.arg(owner)::uuid
  AND file_id IS NOT DISTINCT FROM sqlc.narg(previous_file)::uuid
 RETURNING owner_entity_id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT owner_entity_id FROM written);

-- name: DeleteUserLink :execrows
WITH removed AS (
 DELETE FROM link WHERE id=sqlc.arg(id)::uuid AND owner_entity_id=sqlc.arg(owner)::uuid
  AND file_id IS NOT DISTINCT FROM sqlc.narg(previous_file)::uuid
 RETURNING owner_entity_id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT owner_entity_id FROM removed);
