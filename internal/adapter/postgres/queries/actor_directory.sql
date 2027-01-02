-- name: DirectoryActors :many
-- Query.actors' ordinary directory: the asked kinds' actors in creation order (legacy
-- rowId order), minus the declared directory listing exclusions (the kind's listing_exclusions, and a service
-- profile's service_profile_listing_exclusions), and when terms is given those it meets as a substring, ignoring capitals: an
-- actor's display name, an organization's URL name, contact email, domain or website (rule PAG-09). A match on one of the last
-- three alone discloses it, so it stands only under the matched field's declared read privilege on that organization
-- (read_field_privileges; READ_ORGANIZATION_DETAILS for all three), asked once for the set (none when the set is empty). Each asked kind's gate is its
-- declared `actors` field privilege at the platform (users READ_USERS, legacy usersPaginated, user.resolver.queries.ts:45-63);
-- a kind declaring none has no gate. Each candidate's own READ_META decides it before the page boundary, in
-- chunks of page_size doubling until the page is full or the candidates end (subtree.sql's list chunks), so a face the
-- viewer may not read never takes a slot and only the span the page needs is decided. An agent's discovery scope filters
-- the listing, never its READ: an own_organization one listed by its host account's actor or that organization's
-- associates, admins and owners (actor_account.sql's hosted rule) asks READ_META like a public one, any other
-- own_organization or direct_link one asks UPDATE on itself (its account's admins and the platform roles that
-- administer it; legacy virtual.contributor.service.authorization.ts:153-185, virtual.contributor.resolver.queries.ts:27-43).
WITH RECURSIVE asked AS MATERIALIZED (
 SELECT DISTINCT f.privilege FROM entity_type_config c CROSS JOIN LATERAL unnest(c.read_field_privileges) f(field,privilege)
 WHERE c.entity_type=ANY(sqlc.arg(types)::public.authz_entity_type[]) AND f.field::text='actors'
), gate AS MATERIALIZED (
 SELECT NOT EXISTS(SELECT FROM asked a WHERE a.privilege NOT IN (SELECT v.privilege FROM authz_evaluate(ARRAY(
  SELECT ROW(platform_id(),a.privilege)::public.authz_demand FROM asked a),false) v(target,privilege,allowed,proofs) WHERE v.allowed)) AS allowed
), hosted AS MATERIALIZED (
 SELECT COALESCE(array_agg(a.id),'{}') AS accounts FROM entity a WHERE a.entity_type='account' AND a.parent_id IN (
  SELECT bound_actor() UNION ALL SELECT c.resource_id FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now()))
), hidden AS MATERIALIZED (
 -- the asked kinds' declared exclusions, read once by the requested kinds
 SELECT COALESCE(array_agg(c.entity_type) FILTER (WHERE 'directory'=ANY(c.listing_exclusions)),'{}') AS kinds,
  COALESCE(array_agg(c.entity_type) FILTER (WHERE 'directory'=ANY(c.service_profile_listing_exclusions)),'{}') AS service_kinds
 FROM entity_type_config c WHERE c.entity_type=ANY(sqlc.arg(types)::public.authz_entity_type[])
), listed AS MATERIALIZED (
 SELECT e.id,e.created_at,e.parent_id,e.entity_type,e.handle
 FROM entity e
 WHERE (SELECT allowed FROM gate) AND e.entity_type=ANY(sqlc.arg(types)::public.authz_entity_type[])
  AND e.entity_type<>ALL((SELECT kinds FROM hidden)::public.authz_entity_type[]) AND NOT (e.entity_type=ANY((SELECT service_kinds FROM hidden)::public.authz_entity_type[])
   AND EXISTS(SELECT FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id AND t.namespace='core'
    AND t.name='service_profile' WHERE a.entity_id=e.id AND a.value='true'::jsonb))
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (e.created_at,e.id)>(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
), met AS MATERIALIZED (
 -- the listed actors terms meets by display name, or by an organization's URL name; the profiles read once by the listed ids
 SELECT p.entity_id AS id FROM profile p
 WHERE p.entity_id=ANY(ARRAY(SELECT l.id FROM listed l)) AND p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%'
 UNION SELECT l.id FROM listed l WHERE l.entity_type='organization' AND l.handle ILIKE '%'||sqlc.narg(terms)::text||'%'
), hits AS MATERIALIZED (
 -- the listed organizations it meets only in their contact email, domain or website, read once by their ids, each with the
 -- matched field's declared read privilege: a field without a declared privilege never matches
 SELECT DISTINCT o.id,p.privilege FROM organization o
 CROSS JOIN LATERAL (VALUES ('contactEmail',o.contact_email),('domain',o.domain),('website',o.website)) d(field,value)
 JOIN (SELECT f.field::text AS field,f.privilege FROM entity_type_config c CROSS JOIN LATERAL unnest(c.read_field_privileges) f(field,privilege)
  WHERE c.entity_type='organization') p ON p.field=d.field
 WHERE o.id=ANY(ARRAY(SELECT l.id FROM listed l WHERE l.entity_type='organization' AND l.id NOT IN (SELECT m.id FROM met m)))
  AND d.value ILIKE '%'||sqlc.narg(terms)::text||'%'
), detailed AS MATERIALIZED (
 SELECT DISTINCT v.target FROM authz_evaluate(ARRAY(SELECT ROW(h.id,h.privilege)::public.authz_demand FROM hits h),false)
  v(target,privilege,allowed,proofs)
 WHERE EXISTS(SELECT FROM hits) AND v.allowed
), candidates AS MATERIALIZED (
 SELECT row_number() OVER (ORDER BY l.created_at,l.id) AS pos,l.id,l.created_at,l.parent_id,l.entity_type
 FROM listed l
 WHERE sqlc.narg(terms)::text IS NULL OR l.id IN (SELECT m.id FROM met m) OR l.id IN (SELECT d.target FROM detailed d)
), chunk(k,hi,found,pos) AS (
 -- the progress row (pos NULL) carries the decided span and the readable count; the readable candidates ride beside it
 SELECT 0,0::bigint,0::bigint,NULL::bigint
 UNION ALL
 SELECT w.k+1,w.hi+(sqlc.arg(page_size)::integer::bigint<<w.k),w.found+count(d.pos) OVER (),d.pos
 FROM chunk w CROSS JOIN LATERAL (
  SELECT NULL::bigint AS pos
  UNION ALL
  SELECT c.pos FROM (SELECT array_agg(c.id) AS ids,array_agg(c.parent_id) AS parents,
    array_agg(c.id) FILTER (WHERE c.entity_type IN ('virtual_contributor','service_actor')) AS agent_ids FROM candidates c
    WHERE c.pos>w.hi AND c.pos<=w.hi+(sqlc.arg(page_size)::integer::bigint<<w.k)) span
  -- the span's agents are read once as a set, and only when it holds an agent-backed kind: users and organizations have no agent
  CROSS JOIN LATERAL (SELECT array_agg(g.id) FILTER (WHERE g.discovery_scope='direct_link') AS direct,
    array_agg(g.id) FILTER (WHERE g.discovery_scope='own_organization') AS own FROM agent g
    WHERE span.agent_ids IS NOT NULL AND g.id=ANY(span.agent_ids)) agents
  CROSS JOIN LATERAL authz_evaluate(ARRAY(SELECT ROW(u.id,CASE WHEN u.id=ANY(agents.direct) OR u.id=ANY(agents.own)
    AND u.parent<>ALL((SELECT accounts FROM hosted)::uuid[]) THEN 'UPDATE' ELSE 'READ_META' END::public.authz_privilege)::public.authz_demand
    FROM ROWS FROM(unnest(span.ids),unnest(span.parents)) u(id,parent)),false) v(target,privilege,allowed,proofs)
  JOIN candidates c ON c.id=v.target WHERE v.allowed) d
 WHERE w.pos IS NULL AND w.found<sqlc.arg(page_size)::integer::bigint AND w.hi<(SELECT count(*) FROM candidates)
), page AS MATERIALIZED (
 SELECT c.id,c.created_at FROM chunk w JOIN candidates c ON c.pos=w.pos ORDER BY c.pos LIMIT sqlc.arg(page_size)::integer
)
SELECT g.allowed::boolean AS allowed,x.id,x.created_at FROM gate g LEFT JOIN page x ON g.allowed
ORDER BY x.created_at,x.id;
