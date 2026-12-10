-- name: RoomMentionCandidates :many
-- Scope comment mentions to the nearest private community before evaluating candidate readability.
WITH RECURSIVE readable_room AS MATERIALIZED (
 SELECT r.id,r.kind
 FROM room r CROSS JOIN LATERAL public.authz_evaluate(
   ARRAY[ROW(r.id,'READ'::public.authz_privilege)::public.authz_demand],false) v
 WHERE r.id=sqlc.arg(room)::uuid AND v.allowed
), gate AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM readable_room)::boolean AS allowed
), private_community AS MATERIALIZED (
 SELECT a.id FROM readable_room r CROSS JOIN LATERAL entity_ancestors(r.id) a(id,entity_type,depth)
 JOIN entity_fact f ON f.entity_id=a.id AND f.fact_id='parent_rights_policy'
 WHERE r.kind='comments' AND a.entity_type='space' AND (f.value).string_value='closed'
 ORDER BY a.depth LIMIT 1
), eligible AS NOT MATERIALIZED (
 SELECT e.id,e.created_at,e.entity_type
 FROM entity e
 WHERE e.entity_type=ANY(ARRAY(SELECT cfg.entity_type FROM entity_type_config cfg
   WHERE cfg.is_actor AND cfg.entity_type::text=ANY(sqlc.arg(actor_kinds)::text[])
     AND NOT ('mentions'=ANY(cfg.listing_exclusions))))
   AND NOT (e.entity_type=ANY(ARRAY(SELECT cfg.entity_type FROM entity_type_config cfg
     WHERE 'mentions'=ANY(cfg.service_profile_listing_exclusions))) AND EXISTS(
     SELECT FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
     WHERE a.entity_id=e.id AND t.namespace='core' AND t.name='service_profile' AND a.value='true'::jsonb))
   AND (e.entity_type<>'guest' OR EXISTS(SELECT FROM guest g WHERE g.id=e.id AND g.expires_at>now()))
   AND (NOT EXISTS(SELECT FROM private_community) OR e.id IN (
     SELECT c.actor_id FROM private_community pc JOIN credential c ON c.resource_id=pc.id
     WHERE c.role::public.authz_relation='member' AND (c.expires_at IS NULL OR c.expires_at>now())
   ))
), prefix_matches AS MATERIALIZED (
 -- Read the name range once. The walk slices this row in the same order as the empty-prefix keyset.
 SELECT array_agg(e.id ORDER BY e.created_at,e.id) AS ids,
   array_agg(e.created_at ORDER BY e.created_at,e.id) AS times,
   array_agg(CASE WHEN e.entity_type='guest' THEN p.display_name END ORDER BY e.created_at,e.id) AS names
 FROM profile p JOIN LATERAL (
   SELECT id,created_at,entity_type FROM eligible WHERE id=p.entity_id
     AND (created_at,id)>(COALESCE(sqlc.narg(after_at)::timestamptz,'-infinity'),
       COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'))
   OFFSET 0
 ) e ON true
 WHERE (SELECT allowed FROM gate) AND sqlc.arg(prefix)::text<>''
   AND lower(p.display_name) ^@ lower(sqlc.arg(prefix)::text)
), chunk(after_at,after_id,scanned,found,id,created_at,guest_name) AS (
 SELECT COALESCE(sqlc.narg(after_at)::timestamptz,'-infinity'),
   COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'),
   0::integer,0::bigint,NULL::uuid,NULL::timestamptz,NULL::text
 WHERE (SELECT allowed FROM gate)
 UNION ALL
 SELECT batch.times[cardinality(batch.ids)],batch.ids[cardinality(batch.ids)],
   w.scanned+cardinality(batch.ids),w.found+count(d.id) OVER (),d.id,d.created_at,d.guest_name
 FROM chunk w
 CROSS JOIN LATERAL (
   SELECT array_agg(c.id ORDER BY c.created_at,c.id) AS ids,
     array_agg(c.created_at ORDER BY c.created_at,c.id) AS times,
     array_agg(c.guest_name ORDER BY c.created_at,c.id) AS names,
     array_agg(ROW(c.id,'READ_META'::public.authz_privilege)::public.authz_demand)
       FILTER (WHERE c.guest_name IS NULL) AS demands
   FROM (
     (SELECT e.id,e.created_at,CASE WHEN e.entity_type='guest' THEN p.display_name END AS guest_name
      FROM eligible e JOIN LATERAL (SELECT display_name FROM profile WHERE entity_id=e.id OFFSET 0) p ON true
      WHERE sqlc.arg(prefix)::text='' AND (e.created_at,e.id)>(w.after_at,w.after_id)
      ORDER BY e.created_at,e.id LIMIT 100)
     UNION ALL
     SELECT c.id,m.times[w.scanned+c.pos::integer],m.names[w.scanned+c.pos::integer]
     FROM prefix_matches m CROSS JOIN LATERAL
       unnest(m.ids[w.scanned+1:w.scanned+100]::uuid[]) WITH ORDINALITY AS c(id,pos)
     WHERE sqlc.arg(prefix)::text<>''
   ) c HAVING count(*)>0
 ) batch
 CROSS JOIN LATERAL (
   SELECT ARRAY(SELECT v.target FROM public.authz_evaluate(COALESCE(batch.demands,'{}'::public.authz_demand[]),false) v
     WHERE v.allowed) AS visible
   OFFSET 0 -- Keep the face verdict at the batch boundary, outside the per-candidate join.
 ) face
 CROSS JOIN LATERAL (
   SELECT NULL::uuid AS id,NULL::timestamptz AS created_at,NULL::text AS guest_name
   WHERE cardinality(batch.ids)=100
   UNION ALL
   SELECT c.id,batch.times[c.pos::integer],batch.names[c.pos::integer]
   FROM public.authz_holders(ARRAY[sqlc.arg(room)::uuid],ARRAY['READ']::public.authz_privilege[],
     ARRAY['held','identity','audience']::public.authz_subject_match[],batch.ids) h
   JOIN unnest(batch.ids::uuid[]) WITH ORDINALITY AS c(id,pos) ON c.id=h.actor
   WHERE batch.names[c.pos::integer] IS NOT NULL OR c.id=bound_actor() OR c.id=ANY(face.visible)
 ) d
 WHERE w.id IS NULL AND w.found<sqlc.arg(page_size)::integer
), page AS (
 SELECT id,created_at,guest_name FROM chunk WHERE id IS NOT NULL
 ORDER BY created_at,id LIMIT sqlc.arg(page_size)::integer
)
SELECT g.allowed,p.id,p.created_at,coalesce(p.guest_name,'')::text AS guest_name FROM gate g LEFT JOIN page p ON g.allowed
ORDER BY p.created_at,p.id;
