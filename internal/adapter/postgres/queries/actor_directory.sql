-- name: DirectoryActors :many
-- One round of Query.actors' ordinary directory: the asked kinds' actors in creation order (legacy rowId order) after
-- the cursor, at most span of them, each kind read from its creation-order index and stopped at span; the span lists those
-- not excluded by the declared directory listing exclusions (the kind's listing_exclusions, and a service profile's
-- service_profile_listing_exclusions), and when terms is given those it meets as a substring, ignoring capitals: an
-- actor's display name, an organization's URL name, contact email, domain or website (rule PAG-09). A match on one of the
-- last three alone discloses it, so it stands only under the matched field's declared read privilege on that organization
-- (read_field_privileges; READ_ORGANIZATION_DETAILS for all three), asked once for the span's set (none when the set is
-- empty). Each asked kind's gate is its declared `actors` field privilege at the platform (users READ_USERS, legacy
-- usersPaginated, user.resolver.queries.ts:45-63); a kind declaring none has no gate.
-- Each candidate's own READ_META decides whether it is readable, so a face the viewer may not read never takes a slot;
-- actor_directory.go reads rounds of first+1, then twice the last, until the page is full or a round returns fewer
-- candidates than its span (#237). An agent's discovery scope filters the listing, never its READ: an own_organization
-- one listed by its host account's actor or that organization's associates, admins and owners (actor_account.sql's
-- hosted rule) asks READ_META like a public one, any other own_organization or direct_link one asks UPDATE on itself (its
-- account's admins and the platform roles that administer it; legacy virtual.contributor.service.authorization.ts:153-185,
-- virtual.contributor.resolver.queries.ts:27-43).
WITH asked AS MATERIALIZED (
 SELECT DISTINCT f.privilege FROM entity_type_config c CROSS JOIN LATERAL unnest(c.read_field_privileges) f(field,privilege)
 WHERE c.entity_type=ANY(sqlc.arg(types)::public.authz_entity_type[]) AND f.field::text='actors'
), gate AS MATERIALIZED (
 SELECT NOT EXISTS(SELECT FROM asked a WHERE a.privilege NOT IN (SELECT v.privilege FROM authz_evaluate(ARRAY(
  SELECT ROW(platform_id(),a.privilege)::public.authz_demand FROM asked a),false) v(target,privilege,allowed,proofs) WHERE v.allowed)) AS allowed
), hosted AS MATERIALIZED (
 SELECT COALESCE(array_agg(a.id),'{}') AS accounts FROM entity a WHERE a.entity_type='account' AND a.parent_id=ANY(ARRAY(
  SELECT bound_actor() UNION ALL SELECT c.resource_id FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())))
), hidden AS MATERIALIZED (
 -- the asked kinds' declared exclusions, read once by the requested kinds
 SELECT COALESCE(array_agg(c.entity_type) FILTER (WHERE 'directory'=ANY(c.listing_exclusions)),'{}') AS kinds,
  COALESCE(array_agg(c.entity_type) FILTER (WHERE 'directory'=ANY(c.service_profile_listing_exclusions)),'{}') AS service_kinds
 FROM entity_type_config c WHERE c.entity_type=ANY(sqlc.arg(types)::public.authz_entity_type[])
), place AS MATERIALIZED (
 SELECT COALESCE(sqlc.narg(after_at)::timestamptz,'-infinity') AS at,
  COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000') AS id
), keyed AS NOT MATERIALIZED (
 SELECT e.id,e.created_at,e.parent_id,e.entity_type,e.handle FROM entity e
), span AS MATERIALIZED (
 -- each asked kind is read from its creation-order index (idx_entity_actor_created) from the cursor and stopped at span:
 -- a walk compares the cursor behind its kind, so only an index led by the kind can start there (the creation-order
 -- index of every entity would read the other kinds in between); created_at>'-infinity' is that index's predicate,
 -- which no other statement states; the first four kinds are named one by one
 SELECT e.* FROM (
  (SELECT e.* FROM keyed e WHERE e.entity_type=(sqlc.arg(types)::public.authz_entity_type[])[1]
    AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(types)::public.authz_entity_type[])[1],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
    AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.* FROM keyed e WHERE e.entity_type=(sqlc.arg(types)::public.authz_entity_type[])[2]
    AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(types)::public.authz_entity_type[])[2],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
    AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.* FROM keyed e WHERE e.entity_type=(sqlc.arg(types)::public.authz_entity_type[])[3]
    AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(types)::public.authz_entity_type[])[3],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
    AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.* FROM keyed e WHERE e.entity_type=(sqlc.arg(types)::public.authz_entity_type[])[4]
    AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(types)::public.authz_entity_type[])[4],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
    AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.* FROM unnest((sqlc.arg(types)::public.authz_entity_type[])[5:]) k(kind) CROSS JOIN LATERAL (
    SELECT e.* FROM keyed e WHERE e.entity_type=k.kind
     AND (e.entity_type,e.created_at,e.id)>(k.kind,(SELECT p.at FROM place p),(SELECT p.id FROM place p))
     AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer) e)
 ) e
 WHERE (SELECT allowed FROM gate) AND e.entity_type<>ALL((SELECT kinds FROM hidden)::public.authz_entity_type[])
 ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer
), shown AS MATERIALIZED (
 -- the span's rows the directory lists: no excluded service profile
 SELECT s.* FROM span s
 LEFT JOIN LATERAL (SELECT true AS service FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
   AND t.namespace='core' AND t.name='service_profile'
  WHERE a.entity_id=s.id AND a.value='true'::jsonb AND s.entity_type=ANY((SELECT service_kinds FROM hidden)::public.authz_entity_type[])
  LIMIT 1) x ON true
 WHERE x.service IS NULL
), met AS MATERIALIZED (
 -- the shown actors terms meets by display name, or by an organization's URL name; the profiles read once by the shown ids
 SELECT p.entity_id AS id FROM profile p
 WHERE sqlc.narg(terms)::text IS NOT NULL AND p.entity_id=ANY(ARRAY(SELECT l.id FROM shown l)) AND p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%'
 UNION SELECT l.id FROM shown l WHERE sqlc.narg(terms)::text IS NOT NULL AND l.entity_type='organization' AND l.handle ILIKE '%'||sqlc.narg(terms)::text||'%'
), hits AS MATERIALIZED (
 -- the shown organizations it meets only in their contact email, domain or website, read once by their ids, each with the
 -- matched field's declared read privilege: a field without a declared privilege never matches
 SELECT DISTINCT o.id,p.privilege FROM organization o
 CROSS JOIN LATERAL (VALUES ('contactEmail',o.contact_email),('domain',o.domain),('website',o.website)) d(field,value)
 JOIN (SELECT f.field::text AS field,f.privilege FROM entity_type_config c CROSS JOIN LATERAL unnest(c.read_field_privileges) f(field,privilege)
  WHERE c.entity_type='organization') p ON p.field=d.field
 WHERE sqlc.narg(terms)::text IS NOT NULL
  AND o.id=ANY(ARRAY(SELECT l.id FROM shown l WHERE l.entity_type='organization' AND l.id NOT IN (SELECT m.id FROM met m)))
  AND d.value ILIKE '%'||sqlc.narg(terms)::text||'%'
), detailed AS MATERIALIZED (
 SELECT DISTINCT v.target FROM authz_evaluate(ARRAY(SELECT ROW(h.id,h.privilege)::public.authz_demand FROM hits h),false)
  v(target,privilege,allowed,proofs)
 WHERE EXISTS(SELECT FROM hits) AND v.allowed
), listed AS MATERIALIZED (
 SELECT s.* FROM shown s
 WHERE sqlc.narg(terms)::text IS NULL OR s.id IN (SELECT m.id FROM met m) OR s.id IN (SELECT d.target FROM detailed d)
), agents AS MATERIALIZED (
 -- the listed agents are read once as a set, and only when the span holds an agent-backed kind: users and organizations
 -- have no agent
 SELECT array_agg(g.id) FILTER (WHERE g.discovery_scope='direct_link') AS direct,
  array_agg(g.id) FILTER (WHERE g.discovery_scope='own_organization') AS own
 FROM (SELECT array_agg(s.id) FILTER (WHERE s.entity_type IN ('virtual_contributor','service_actor')) AS ids FROM listed s) a
 JOIN agent g ON a.ids IS NOT NULL AND g.id=ANY(a.ids)
), readable AS MATERIALIZED (
 SELECT v.target FROM authz_evaluate(ARRAY(SELECT ROW(s.id,CASE WHEN s.id=ANY((SELECT a.direct FROM agents a)::uuid[])
   OR s.id=ANY((SELECT a.own FROM agents a)::uuid[]) AND s.parent_id<>ALL((SELECT accounts FROM hosted)::uuid[])
   THEN 'UPDATE' ELSE 'READ_META' END::public.authz_privilege)::public.authz_demand
   FROM listed s),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT g.allowed::boolean AS allowed,s.id,s.created_at,(s.id IN (SELECT r.target FROM readable r))::boolean AS readable
FROM gate g LEFT JOIN span s ON g.allowed
ORDER BY s.created_at,s.id;

-- name: DirectoryActorKeys :many
-- actors(filter.ids) above its page: the asked ids' creation keys after the cursor, in creation order, so the faces read
-- only the spans the page needs (actor_directory.go actorFacesByID); each face still decides its own row.
SELECT e.id FROM entity e
WHERE e.id=ANY(sqlc.arg(ids)::uuid[]) AND (sqlc.narg(types)::text[] IS NULL OR e.entity_type::text=ANY(sqlc.narg(types)::text[]))
 AND (sqlc.narg(after_at)::timestamptz IS NULL OR (e.created_at,e.id)>(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
ORDER BY e.created_at,e.id;
