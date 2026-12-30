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
-- One round of the admin listing, each listed kind admitted by its declared admin_list_privilege. terms matches the
-- display, first and last name; platform_role joins that role's live platform credentials, admitted by its declared
-- holders_read_privilege alone, in place of the kinds' admin list privileges; listed and search visibility select agents.
-- email and nameOrEmail filter under that admission; a match only through the address (every email match, a nameOrEmail
-- match on no name) stays only under READ_USER_PII on that user. A round reads each listed kind in the page order (handle,
-- or creation time oldest first) from the cursor through its index and stops at span, then applies the row filters to
-- those rows; one evaluator call answers admission and the round's address matches before anything is paged, the
-- transfer filter decides the round's matches by TRANSFER_RESOURCE_ACCEPT on their accounts, and another call asks
-- READ_USER_PII on each windowed user: the first `need` passing rows, the rows the page still needs. actors.go reads
-- rounds of the page size, then twice the last, until the page is full or a round returns fewer candidates than its span
-- (#237); a selected total is ListActorsAdminTotal.
WITH requested AS MATERIALIZED (
    SELECT r.entity_type,cfg.is_actor,cfg.admin_list_privilege,cfg.specialization_table
    FROM (SELECT DISTINCT unnest(sqlc.arg('types')::public.authz_entity_type[]) AS entity_type) r
    LEFT JOIN LATERAL (
        SELECT is_actor,admin_list_privilege,specialization_table FROM entity_type_config WHERE entity_type=r.entity_type OFFSET 0
    ) cfg ON true
), role_question AS MATERIALIZED (
    SELECT DISTINCT r.holders_read_privilege AS privilege FROM credential_allowed_role r
    WHERE r.resource_type='platform' AND r.resource_id IS NULL AND r.role::text=sqlc.narg('platform_role')::text
), place AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(after_created)::timestamptz,'-infinity') AS at,COALESCE(sqlc.narg('after_handle')::text,'') AS handle,
        COALESCE(sqlc.narg('after_id')::uuid,'00000000-0000-0000-0000-000000000000') AS id
), walked AS NOT MATERIALIZED (
    SELECT e.id,e.entity_type,e.handle,e.created_at FROM entity e
), span AS MATERIALIZED (
    -- each listed kind is read from its index (idx_entity_actor_created oldest first, else idx_entity_actor_handle) from the
    -- cursor and stopped at span: a walk compares the cursor behind its kind, so only an index led by the kind can start
    -- there; a handle walk skips the handleless rows as the order always did; created_at>'-infinity' and handle>'' are
    -- the two indexes' predicates, which no other statement states; the first four kinds are named one by one
    SELECT c.* FROM (
        (SELECT e.*,e.created_at AS sort_created,''::text AS sort_handle FROM (
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[1]
                AND (e.entity_type,e.created_at,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[1],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
                AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[2]
                AND (e.entity_type,e.created_at,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[2],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
                AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[3]
                AND (e.entity_type,e.created_at,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[3],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
                AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[4]
                AND (e.entity_type,e.created_at,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[4],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
                AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM unnest((sqlc.arg('types')::public.authz_entity_type[])[5:]) k(kind) CROSS JOIN LATERAL (
                SELECT e.* FROM walked e WHERE e.entity_type=k.kind
                 AND (e.entity_type,e.created_at,e.id)>(k.kind,(SELECT p.at FROM place p),(SELECT p.id FROM place p))
                 AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::int) e)
        ) e WHERE sqlc.arg(oldest_first)::boolean)
        UNION ALL
        (SELECT e.*,'epoch'::timestamptz,e.handle FROM (
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[1]
                AND (e.entity_type,e.handle,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[1],(SELECT p.handle FROM place p),(SELECT p.id FROM place p))
                AND e.handle>'' ORDER BY e.handle,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[2]
                AND (e.entity_type,e.handle,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[2],(SELECT p.handle FROM place p),(SELECT p.id FROM place p))
                AND e.handle>'' ORDER BY e.handle,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[3]
                AND (e.entity_type,e.handle,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[3],(SELECT p.handle FROM place p),(SELECT p.id FROM place p))
                AND e.handle>'' ORDER BY e.handle,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM walked e WHERE e.entity_type=(sqlc.arg('types')::public.authz_entity_type[])[4]
                AND (e.entity_type,e.handle,e.id)>((sqlc.arg('types')::public.authz_entity_type[])[4],(SELECT p.handle FROM place p),(SELECT p.id FROM place p))
                AND e.handle>'' ORDER BY e.handle,e.id LIMIT sqlc.arg(span)::int)
            UNION ALL
            (SELECT e.* FROM unnest((sqlc.arg('types')::public.authz_entity_type[])[5:]) k(kind) CROSS JOIN LATERAL (
                SELECT e.* FROM walked e WHERE e.entity_type=k.kind
                 AND (e.entity_type,e.handle,e.id)>(k.kind,(SELECT p.handle FROM place p),(SELECT p.id FROM place p))
                 AND e.handle>'' ORDER BY e.handle,e.id LIMIT sqlc.arg(span)::int) e)
        ) e WHERE NOT sqlc.arg(oldest_first)::boolean)
    ) c ORDER BY c.sort_created,c.sort_handle,c.id LIMIT sqlc.arg(span)::int
), candidates AS MATERIALIZED (
    -- the round's rows the row filters keep, each detail read only when an active filter needs it
    SELECT c.id,c.sort_created,c.sort_handle,cfg.specialization_table,u.email,
        sqlc.narg('email')::text IS NOT NULL OR s.q IS NOT NULL
         AND NOT COALESCE(p.display_name ILIKE s.q OR u.first_name ILIKE s.q OR u.last_name ILIKE s.q,false) AS by_address
    FROM span c CROSS JOIN (SELECT '%'||NULLIF(sqlc.narg(name_or_email)::text,'')||'%' AS q) s
    JOIN LATERAL (SELECT specialization_table FROM entity_type_config WHERE entity_type=c.entity_type OFFSET 0) cfg ON true
    LEFT JOIN LATERAL (
        SELECT display_name FROM profile WHERE entity_id=c.id
          AND (sqlc.narg('terms')::text IS NOT NULL OR NULLIF(sqlc.narg(name_or_email)::text,'') IS NOT NULL) LIMIT 1
    ) p ON true
    LEFT JOIN LATERAL (
        SELECT email,first_name,last_name,status FROM "user" WHERE cfg.specialization_table='user' AND id=c.id
          AND (sqlc.narg('terms')::text IS NOT NULL OR sqlc.narg('email')::text IS NOT NULL
            OR NULLIF(sqlc.narg(name_or_email)::text,'') IS NOT NULL OR sqlc.narg('status')::text IS NOT NULL) LIMIT 1
    ) u ON true
    LEFT JOIN LATERAL (
        SELECT verification_state,status FROM organization WHERE cfg.specialization_table='organization' AND id=c.id
          AND (sqlc.narg('verification')::text IS NOT NULL OR sqlc.narg('status')::text IS NOT NULL) LIMIT 1
    ) o ON true
    LEFT JOIN LATERAL (
        SELECT status,listed,discovery_scope FROM agent WHERE cfg.specialization_table='agent' AND id=c.id
          AND (sqlc.narg('status')::text IS NOT NULL OR sqlc.narg('listed')::boolean IS NOT NULL
            OR sqlc.narg('discovery_scope')::text IS NOT NULL) LIMIT 1
    ) ag ON true
    LEFT JOIN LATERAL (
        SELECT true AS held FROM entity a WHERE a.parent_id=c.id AND a.id<>c.id AND a.entity_type='account'
          AND sqlc.narg('has_account')::boolean IS NOT NULL LIMIT 1
    ) acc ON true
    LEFT JOIN LATERAL (
        SELECT true AS held FROM credential r WHERE r.actor_id=c.id AND r.resource_id=platform_id()
          AND r.role::text=sqlc.narg('platform_role')::text AND (r.expires_at IS NULL OR r.expires_at>now()) LIMIT 1
    ) pr ON true
    WHERE (sqlc.narg('terms')::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg('terms')::text||'%'
           OR u.first_name ILIKE '%'||sqlc.narg('terms')::text||'%' OR u.last_name ILIKE '%'||sqlc.narg('terms')::text||'%')
      AND (sqlc.narg('verification')::text IS NULL OR o.verification_state = sqlc.narg('verification')::text)
      AND (sqlc.narg('status')::text IS NULL OR COALESCE(u.status, o.status, ag.status) = sqlc.narg('status')::text)
      AND (sqlc.narg('has_account')::boolean IS NULL OR (acc.held IS NOT NULL)=sqlc.narg('has_account')::boolean)
      AND (sqlc.narg('platform_role')::text IS NULL OR pr.held IS NOT NULL)
      AND (sqlc.narg('listed')::boolean IS NULL OR ag.listed = sqlc.narg('listed')::boolean)
      AND (sqlc.narg('discovery_scope')::text IS NULL OR ag.discovery_scope::text = sqlc.narg('discovery_scope')::text)
      AND (sqlc.narg('email')::text IS NULL OR u.email ILIKE '%'||sqlc.narg('email')::text||'%')
      AND (s.q IS NULL OR p.display_name ILIKE s.q OR u.first_name ILIKE s.q OR u.last_name ILIKE s.q OR u.email ILIKE s.q)
), answers AS MATERIALIZED (
    SELECT result.* FROM public.authz_evaluate(ARRAY(
        SELECT ROW(d.target,d.privilege)::public.authz_demand FROM (
            SELECT platform_id() AS target,r.admin_list_privilege AS privilege
            FROM requested r WHERE r.is_actor AND r.admin_list_privilege IS NOT NULL
              AND sqlc.narg('platform_role')::text IS NULL
            UNION SELECT platform_id(),q.privilege FROM role_question q
            UNION SELECT h.id,'READ_USER_PII'::public.authz_privilege FROM candidates h WHERE h.by_address
        ) d ORDER BY d.target,d.privilege
    ),false) AS result(target,privilege,allowed,proofs)
), admission AS MATERIALIZED (
    -- Enter the checked boundary even when no kinds or candidates remain.
    SELECT (SELECT count(*) FROM answers)>=0 AND NOT EXISTS (
        SELECT FROM requested r LEFT JOIN answers a ON a.target=platform_id() AND a.privilege=r.admin_list_privilege
        WHERE r.is_actor IS DISTINCT FROM true OR sqlc.narg('platform_role')::text IS NULL
          AND (r.admin_list_privilege IS NULL OR a.allowed IS DISTINCT FROM true)
    ) AND (sqlc.narg('platform_role')::text IS NULL OR EXISTS(SELECT FROM role_question q JOIN answers a
        ON a.target=platform_id() AND a.privilege=q.privilege AND a.allowed)) AS admitted
), matched AS MATERIALIZED (
    SELECT h.* FROM candidates h
    WHERE (SELECT a.admitted FROM admission a) AND (NOT h.by_address OR h.id IN (SELECT a.target FROM answers a
        WHERE a.privilege='READ_USER_PII' AND a.allowed))
), accepting AS MATERIALIZED (
    -- the transfer filter: whether one of a match's accounts accepts the transfer (no account accepts none), one call
    SELECT DISTINCT a.parent_id AS actor FROM entity a WHERE a.id=ANY(ARRAY(SELECT v.target FROM public.authz_evaluate(ARRAY(
        SELECT ROW(n.id,'TRANSFER_RESOURCE_ACCEPT')::public.authz_demand FROM matched m
        CROSS JOIN LATERAL (SELECT n.id FROM entity n WHERE n.parent_id=m.id AND n.id<>m.id AND n.entity_type='account' OFFSET 0) n
        WHERE sqlc.narg('can_accept_transfer')::boolean IS NOT NULL),false) v(target,privilege,allowed,proofs) WHERE v.allowed))
), windowed AS MATERIALIZED (
    SELECT w.id,COALESCE(w.email,u.email) AS window_email FROM (
        SELECT m.* FROM matched m WHERE sqlc.narg('can_accept_transfer')::boolean IS NULL
          OR (m.id IN (SELECT x.actor FROM accepting x))=sqlc.narg('can_accept_transfer')::boolean
        ORDER BY m.sort_created,m.sort_handle,m.id LIMIT sqlc.arg(need)::int) w
    LEFT JOIN LATERAL (
        SELECT email FROM "user" WHERE w.specialization_table='user' AND id=w.id AND w.email IS NULL LIMIT 1
    ) u ON true
), pii AS MATERIALIZED (
    SELECT v.target FROM public.authz_evaluate(ARRAY(
        SELECT ROW(w.id,'READ_USER_PII')::public.authz_demand FROM windowed w WHERE w.window_email IS NOT NULL ORDER BY w.id
    ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), page AS MATERIALIZED (
    -- every row of the round, for the caller's count and cursor; the windowed ones with their face
    SELECT c.id,c.entity_type,c.handle,c.created_at,c.sort_created,c.sort_handle,w.passes,
        p.display_name,p.tagline,p.description,ue.email,o.verification_state,ag.kind::public.authz_entity_kind AS agent_kind
    FROM span c
    CROSS JOIN LATERAL (SELECT COALESCE(c.id=ANY((SELECT array_agg(x.id) FROM windowed x)::uuid[]),false) AS passes) w
    JOIN LATERAL (SELECT specialization_table FROM entity_type_config WHERE entity_type=c.entity_type OFFSET 0) cfg ON true
    LEFT JOIN LATERAL (
        SELECT display_name,tagline,description FROM profile WHERE entity_id=c.id AND w.passes LIMIT 1
    ) p ON true
    LEFT JOIN LATERAL (
        SELECT email FROM "user" WHERE cfg.specialization_table='user' AND id=c.id
          AND c.id=ANY((SELECT array_agg(v.target) FROM pii v)::uuid[]) LIMIT 1
    ) ue ON true
    LEFT JOIN LATERAL (
        SELECT verification_state FROM organization WHERE cfg.specialization_table='organization' AND id=c.id AND w.passes LIMIT 1
    ) o ON true
    LEFT JOIN LATERAL (
        SELECT kind FROM agent WHERE cfg.specialization_table='agent' AND id=c.id AND w.passes LIMIT 1
    ) ag ON true
)
-- The control row distinguishes denied admission from an admitted empty round; passes marks the windowed rows.
SELECT a.admitted,p.id,p.entity_type,p.handle,p.created_at,COALESCE(p.passes,false)::boolean AS passes,p.display_name,p.tagline,p.description,p.email,
    p.verification_state,p.agent_kind
FROM admission a LEFT JOIN page p ON a.admitted
ORDER BY p.sort_created,p.sort_handle,p.id;

-- name: ListActorsAdminTotal :one
-- The admin listing's totalCount, run only when it is selected: admission and every address match's READ_USER_PII in one
-- evaluator call before anything is counted, then the cursor-free matches, under the transfer filter by every match's
-- account verdict.
WITH requested AS MATERIALIZED (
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
        o.verification_state, ag.kind::public.authz_entity_kind AS agent_kind, u.first_name,u.last_name,r.specialization_table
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
), hits AS MATERIALIZED (
    SELECT c.*,sqlc.narg('email')::text IS NOT NULL OR s.q IS NOT NULL
        AND NOT COALESCE(c.display_name ILIKE s.q OR c.first_name ILIKE s.q OR c.last_name ILIKE s.q,false) AS by_address
    FROM candidates c CROSS JOIN (SELECT '%'||NULLIF(sqlc.narg(name_or_email)::text,'')||'%' AS q) s
    WHERE (sqlc.narg('email')::text IS NULL OR c.email ILIKE '%'||sqlc.narg('email')::text||'%')
      AND (s.q IS NULL OR c.display_name ILIKE s.q OR c.first_name ILIKE s.q OR c.last_name ILIKE s.q OR c.email ILIKE s.q)
), answers AS MATERIALIZED (
    SELECT result.* FROM public.authz_evaluate(ARRAY(
        SELECT ROW(d.target,d.privilege)::public.authz_demand FROM (
            SELECT platform_id() AS target,r.admin_list_privilege AS privilege
            FROM requested r WHERE r.is_actor AND r.admin_list_privilege IS NOT NULL
              AND sqlc.narg('platform_role')::text IS NULL
            UNION SELECT platform_id(),q.privilege FROM role_question q
            UNION SELECT h.id,'READ_USER_PII'::public.authz_privilege FROM hits h WHERE h.by_address
        ) d ORDER BY d.target,d.privilege
    ),false) AS result(target,privilege,allowed,proofs)
), admission AS MATERIALIZED (
    -- Enter the checked boundary even when no kinds or candidates remain.
    SELECT (SELECT count(*) FROM answers)>=0 AND NOT EXISTS (
        SELECT FROM requested r LEFT JOIN answers a ON a.target=platform_id() AND a.privilege=r.admin_list_privilege
        WHERE r.is_actor IS DISTINCT FROM true OR sqlc.narg('platform_role')::text IS NULL
          AND (r.admin_list_privilege IS NULL OR a.allowed IS DISTINCT FROM true)
    ) AND (sqlc.narg('platform_role')::text IS NULL OR EXISTS(SELECT FROM role_question q JOIN answers a
        ON a.target=platform_id() AND a.privilege=q.privilege AND a.allowed)) AS admitted
), matched AS MATERIALIZED (
    SELECT h.* FROM hits h
    WHERE NOT h.by_address OR h.id IN (SELECT a.target FROM answers a WHERE a.privilege='READ_USER_PII' AND a.allowed)
), transfer_total AS MATERIALIZED (
    -- the transfer filter's total: every match's account verdict in one call
    SELECT count(*) AS n FROM matched c
    WHERE (c.id IN (SELECT a.parent_id FROM entity a WHERE a.id=ANY(ARRAY(SELECT v.target FROM public.authz_evaluate(ARRAY(
        SELECT ROW(n.id,'TRANSFER_RESOURCE_ACCEPT')::public.authz_demand FROM matched m
        CROSS JOIN LATERAL (SELECT n.id FROM entity n WHERE n.parent_id=m.id AND n.id<>m.id AND n.entity_type='account' OFFSET 0) n
        ),false) v(target,privilege,allowed,proofs) WHERE v.allowed))))=sqlc.narg('can_accept_transfer')::boolean
)
SELECT a.admitted,(CASE WHEN NOT a.admitted THEN 0
  WHEN sqlc.narg('can_accept_transfer')::boolean IS NULL THEN (SELECT count(*) FROM matched)
  ELSE (SELECT n FROM transfer_total) END)::int AS total_count
FROM admission a;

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
