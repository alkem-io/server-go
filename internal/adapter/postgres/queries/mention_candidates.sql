-- name: RoomMentionCandidates :many
-- One round of a room's mention candidates in creation order after the cursor, at most span of them. With no prefix each
-- mentionable kind is read from its creation-order index and stopped at span; in a comment room under a private community
-- the community's member credentials are the candidates. With a prefix the name index finds the matches. A community's
-- members and the name matches carry no creation order of their own, so their round reads their keys after the cursor and
-- keeps the first span; profiles, listing exclusions, room holders and verdicts are read for the span only. A candidate is
-- readable when it is listed, may READ the room and the viewer may face it (a guest by its name, the viewer itself);
-- actor_directory.go reads rounds of first+1, then twice the last, until the page is full or a round returns fewer
-- candidates than its span (#237).
WITH readable_room AS MATERIALIZED (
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
), kinds AS MATERIALIZED (
 SELECT cfg.entity_type FROM entity_type_config cfg
 WHERE cfg.is_actor AND cfg.entity_type=ANY(sqlc.arg(actor_kinds)::public.authz_entity_type[]) AND NOT ('mentions'=ANY(cfg.listing_exclusions))
), place AS MATERIALIZED (
 SELECT COALESCE(sqlc.narg(after_at)::timestamptz,'-infinity') AS at,
  COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000') AS id
), keyed AS NOT MATERIALIZED (
 SELECT e.id,e.created_at,e.entity_type FROM entity e
 WHERE (e.created_at,e.id)>((SELECT p.at FROM place p),(SELECT p.id FROM place p))
), span AS MATERIALIZED (
 SELECT c.id,c.created_at,c.entity_type FROM (
   -- each mentionable kind is read from its creation-order index (idx_entity_actor_created) from the cursor and stopped at
   -- span: a walk compares the cursor behind its kind, so only an index led by the kind can start there (the
   -- creation-order index of every entity would read the other kinds in between); created_at>'-infinity' is that
   -- index's predicate, which no other statement states; the first four kinds are named one by one
   (SELECT e.* FROM (
     (SELECT e.id,e.created_at,e.entity_type FROM entity e WHERE e.entity_type=(sqlc.arg(actor_kinds)::public.authz_entity_type[])[1]
      AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(actor_kinds)::public.authz_entity_type[])[1],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
      AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
     UNION ALL
     (SELECT e.id,e.created_at,e.entity_type FROM entity e WHERE e.entity_type=(sqlc.arg(actor_kinds)::public.authz_entity_type[])[2]
      AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(actor_kinds)::public.authz_entity_type[])[2],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
      AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
     UNION ALL
     (SELECT e.id,e.created_at,e.entity_type FROM entity e WHERE e.entity_type=(sqlc.arg(actor_kinds)::public.authz_entity_type[])[3]
      AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(actor_kinds)::public.authz_entity_type[])[3],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
      AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
     UNION ALL
     (SELECT e.id,e.created_at,e.entity_type FROM entity e WHERE e.entity_type=(sqlc.arg(actor_kinds)::public.authz_entity_type[])[4]
      AND (e.entity_type,e.created_at,e.id)>((sqlc.arg(actor_kinds)::public.authz_entity_type[])[4],(SELECT p.at FROM place p),(SELECT p.id FROM place p))
      AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer)
     UNION ALL
     (SELECT e.* FROM unnest((sqlc.arg(actor_kinds)::public.authz_entity_type[])[5:]) k(kind) CROSS JOIN LATERAL (
       SELECT e.id,e.created_at,e.entity_type FROM entity e WHERE e.entity_type=k.kind
        AND (e.entity_type,e.created_at,e.id)>(k.kind,(SELECT p.at FROM place p),(SELECT p.id FROM place p))
        AND e.created_at>'-infinity' ORDER BY e.created_at,e.id LIMIT sqlc.arg(span)::integer) e)
    ) e
    WHERE sqlc.arg(prefix)::text='' AND NOT EXISTS(SELECT FROM private_community) AND e.entity_type IN (SELECT k.entity_type FROM kinds k))
   UNION ALL
   (SELECT e.* FROM private_community pc
    CROSS JOIN LATERAL (SELECT m.actor_id FROM credential m WHERE m.resource_id=pc.id AND m.role::public.authz_relation='member'
     AND (m.expires_at IS NULL OR m.expires_at>now()) OFFSET 0) m
    CROSS JOIN LATERAL (SELECT e.* FROM keyed e WHERE e.id=m.actor_id AND e.entity_type=ANY(ARRAY(SELECT k.entity_type FROM kinds k))
     OFFSET 0) e
    WHERE sqlc.arg(prefix)::text='')
   UNION ALL
   (SELECT e.* FROM (SELECT entity_id FROM profile
        WHERE sqlc.arg(prefix)::text<>'' AND lower(display_name) ^@ lower(sqlc.arg(prefix)::text) OFFSET 0) p
       CROSS JOIN LATERAL (SELECT e.* FROM keyed e WHERE e.id=p.entity_id AND e.entity_type=ANY(ARRAY(SELECT k.entity_type FROM kinds k))
        OFFSET 0) e
       WHERE NOT EXISTS(SELECT FROM private_community) OR EXISTS(SELECT FROM private_community pc JOIN credential m ON m.resource_id=pc.id
        WHERE m.actor_id=e.id AND m.role::public.authz_relation='member' AND (m.expires_at IS NULL OR m.expires_at>now())))
 ) c WHERE (SELECT allowed FROM gate)
 ORDER BY c.created_at,c.id LIMIT sqlc.arg(span)::integer
), listed AS MATERIALIZED (
 -- the span's rows mentions list: a profile, no excluded service profile, no expired guest
 SELECT s.id,CASE WHEN s.entity_type='guest' THEN p.display_name END AS guest_name FROM span s
 JOIN LATERAL (SELECT display_name FROM profile WHERE entity_id=s.id OFFSET 0) p ON true
 LEFT JOIN LATERAL (SELECT true AS service FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
      AND t.namespace='core' AND t.name='service_profile'
     WHERE a.entity_id=s.id AND a.value='true'::jsonb AND s.entity_type=ANY(ARRAY(SELECT cfg.entity_type FROM entity_type_config cfg
      WHERE 'mentions'=ANY(cfg.service_profile_listing_exclusions))) LIMIT 1) x ON true
 LEFT JOIN LATERAL (SELECT g.expires_at FROM guest g WHERE g.id=s.id AND s.entity_type='guest' OFFSET 0) g ON true
 WHERE x.service IS NULL AND (s.entity_type<>'guest' OR g.expires_at>now())
), visible AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(s.id,'READ_META'::public.authz_privilege)::public.authz_demand
      FROM listed s WHERE s.guest_name IS NULL),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), holders AS MATERIALIZED (
 SELECT h.actor::uuid AS actor FROM public.authz_holders(ARRAY[sqlc.arg(room)::uuid],ARRAY['READ']::public.authz_privilege[],
      ARRAY['held','identity','audience']::public.authz_subject_match[],ARRAY(SELECT s.id FROM listed s)) h(target,actor,privilege)
), page AS MATERIALIZED (
 SELECT s.id,s.created_at,l.guest_name,(l.id IS NOT NULL AND s.id IN (SELECT h.actor FROM holders h)
     AND (l.guest_name IS NOT NULL OR s.id=bound_actor() OR s.id IN (SELECT v.target FROM visible v)))::boolean AS readable
 FROM span s LEFT JOIN listed l ON l.id=s.id
)
SELECT g.allowed,p.id,p.created_at,coalesce(p.guest_name,'')::text AS guest_name,coalesce(p.readable,false)::boolean AS readable
FROM gate g LEFT JOIN page p ON g.allowed
ORDER BY p.created_at,p.id;
