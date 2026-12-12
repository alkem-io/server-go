CREATE TEMP TABLE import_rooms ON COMMIT DROP AS
 WITH source_rooms AS (
  SELECT s.*,CASE s.type
    WHEN 'conversation_direct' THEN 'direct' WHEN 'conversation_group' THEN 'group'
    WHEN 'conversation' THEN CASE WHEN jsonb_array_length(s.members)<=2 THEN 'direct' ELSE 'group' END
    WHEN 'updates' THEN 'updates' END::authz_entity_kind kind,
   CASE WHEN s.conversation_id IS NULL THEN b.target_id ELSE root.id END parent_id,
   actors.members_count,actors.resolved,actors.actor_ids
  FROM jsonb_to_recordset($1::jsonb->'rooms') s(id uuid,conversation_id uuid,space_id uuid,
    created_at timestamptz,updated_at timestamptz,type text,display_name text,members jsonb)
  CROSS JOIN entity root
  LEFT JOIN import_entity_ids b ON b.source_table='space' AND b.source_id=s.space_id
  CROSS JOIN LATERAL (
   SELECT count(*) members_count,count(e.id) resolved,array_agg(e.id ORDER BY e.id) actor_ids
   FROM jsonb_to_recordset(s.members) m(actor_id uuid)
   LEFT JOIN entity e ON e.id=m.actor_id AND e.entity_type IN ('user','virtual_contributor','service_actor')
  ) actors WHERE root.entity_type='messaging'
 ), pairs AS (
  SELECT *,CASE WHEN kind='direct' AND resolved=2 THEN conversation_pair(actor_ids[1],actor_ids[2]) END pair_key,
   CASE WHEN id IS NULL OR created_at IS NULL THEN 'missing_source_room'
    WHEN parent_id IS NULL THEN 'unmapped_room_owner'
    WHEN kind IS NULL THEN 'unknown_room_type'
    WHEN kind IN ('direct','group') AND members_count=0 OR kind='direct' AND members_count=1 THEN 'room_member_cardinality'
    WHEN kind='direct' AND members_count>2 THEN 'invalid_direct_pair'
    WHEN members_count<>resolved THEN 'unmapped_room_member'
    WHEN kind='group' AND length(btrim(display_name))=0 THEN 'group_title_shape'
   END reason
  FROM source_rooms
 ), checked AS (
  SELECT *,CASE WHEN reason IS NOT NULL THEN reason
   WHEN count(*) FILTER(WHERE reason IS NULL) OVER(PARTITION BY id)>1 THEN 'shared_room_owner'
  END refusal
  FROM pairs
 )
 -- The oldest admitted room keeps the canonical pair. Each source room still maps to it.
 SELECT *,CASE WHEN pair_key IS NOT NULL AND refusal IS NULL THEN first_value(id) OVER pair ELSE id END target_id,
  CASE WHEN pair_key IS NOT NULL AND refusal IS NULL THEN max(updated_at) OVER pair ELSE updated_at END target_updated_at
 FROM checked
 WINDOW pair AS (PARTITION BY pair_key,(refusal IS NULL) ORDER BY created_at,id
  ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING);

UPDATE entity SET created_at=m.created_at,updated_at=m.updated_at
 FROM jsonb_to_record(NULLIF($1::jsonb->'messaging','null'::jsonb)) m(created_at timestamptz,updated_at timestamptz)
 WHERE entity_type='messaging' AND parent_id=platform_id() AND m.created_at IS NOT NULL;

INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT r.id,'room',r.parent_id,m.entity_id,r.created_at,r.target_updated_at
 FROM import_rooms r CROSS JOIN entity_marker m
 WHERE r.refusal IS NULL AND r.id=r.target_id AND m.name='legacy-unrecorded-creator';
INSERT INTO room(id,kind,pair_key)
 SELECT id,kind,pair_key FROM import_rooms WHERE refusal IS NULL AND id=target_id;
INSERT INTO credential(actor_id,resource_id,role,issued_by,created_at)
-- Both participants of a direct room are its admins; a group room's
-- creator, resolved from the same-capture m.room.create (history_write.sql), becomes admin while a participant; others stay members.
 SELECT m.actor_id,r.target_id,CASE r.kind WHEN 'direct' THEN 'admin' ELSE 'member' END::authz_credential_role,
  issuer.entity_id,min(m.created_at)
 FROM import_rooms r CROSS JOIN LATERAL jsonb_to_recordset(r.members) m(actor_id uuid,created_at timestamptz)
 CROSS JOIN entity_marker issuer WHERE r.refusal IS NULL AND issuer.name='legacy-unrecorded-issuer'
 GROUP BY m.actor_id,r.target_id,r.kind,issuer.entity_id;

INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT 'room',id,target_id,parent_id FROM import_rooms WHERE refusal IS NULL
 UNION ALL
 SELECT 'room',h.room_id,r.id,e.parent_id FROM import_comments_history h
 JOIN room r ON r.id=h.room_id JOIN entity e ON e.id=r.id WHERE h.has_history;

CREATE TEMP TABLE import_post_reactions ON COMMIT DROP AS
 SELECT r.id,p.id post_id,e.id actor_id,c.id value_id,r.created_at,
  CASE WHEN p.id IS NULL THEN 'unmapped_post' WHEN e.id IS NULL THEN 'unmapped_reactor'
   WHEN c.id IS NULL THEN 'unmapped_emoji' END refusal
 FROM jsonb_to_recordset($1::jsonb->'reactions') r(id uuid,post_id uuid,actor_id uuid,emoji text,created_at timestamptz)
 LEFT JOIN post p ON p.id=r.post_id LEFT JOIN entity e ON e.id=r.actor_id
 LEFT JOIN (
  SELECT v.id,v.value FROM choice v JOIN choice_set s ON s.id=v.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
  WHERE t.namespace='core' AND t.name='reaction' AND s.owner_entity_id=platform_id()
 ) c ON c.value=r.emoji;
INSERT INTO label(entity_id,value_id,actor_id,created_at)
 SELECT post_id,value_id,actor_id,created_at FROM import_post_reactions WHERE refusal IS NULL;

CREATE TEMP TABLE import_other_comments ON COMMIT DROP AS
 SELECT s.id,CASE WHEN b.target_id IS NULL THEN 'unmapped_comment_owner'
  WHEN r.id IS NULL THEN 'missing_comment_child'
  WHEN h.has_history AND r.id<>s.room_id THEN 'unmapped_comment_history' END refusal
 FROM jsonb_to_recordset($1::jsonb->'comments') s(family text,id uuid,room_id uuid)
 LEFT JOIN import_entity_ids b ON b.source_table=s.family AND b.source_id=s.id
 LEFT JOIN entity e ON e.parent_id=b.target_id AND e.entity_type='room'
 LEFT JOIN room r ON r.id=e.id AND r.kind='comments'
 LEFT JOIN import_comments_history h ON h.room_id=s.room_id;

CREATE TEMP TABLE import_non_user_actors ON COMMIT DROP AS
 SELECT value::uuid id FROM jsonb_array_elements_text($1::jsonb->'non_user_actors');

DECLARE import_rooms_report CURSOR FOR WITH totals AS (
 SELECT count(*) n,count(*) FILTER(WHERE refusal IS NULL) written,count(*) FILTER(WHERE refusal IS NOT NULL) refused
 FROM import_rooms
), reasons AS (
 SELECT refusal,count(*) c,jsonb_agg(COALESCE(id,conversation_id,space_id) ORDER BY id) ids
 FROM import_rooms WHERE refusal IS NOT NULL GROUP BY refusal
)
 SELECT jsonb_build_object(
 'MSG02',jsonb_build_object('Read',n,'Written',written,'Skipped',refused,
  'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',c,'IDs',ids)) FROM reasons),'{}')),
 'MSG02/merged_direct_rooms',(SELECT jsonb_build_object('Written',count(*),'AlteredIDs',array_agg(id ORDER BY id),
  'Mappings',jsonb_agg(jsonb_build_object('source_id',id,'target_id',target_id) ORDER BY id))
  FROM import_rooms WHERE refusal IS NULL AND id<>target_id),
 'MSG03',(SELECT jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE refusal IS NULL),
  'Skipped',count(*) FILTER(WHERE refusal IS NOT NULL),'Refusals',COALESCE((
   SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',c,'IDs',ids)) FROM (
    SELECT refusal,count(*) c,jsonb_agg(id ORDER BY id) ids FROM import_other_comments WHERE refusal IS NOT NULL GROUP BY refusal
   ) reasons),'{}')) FROM import_other_comments),
 'MSG01/post_reactions',(SELECT jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE refusal IS NULL),
  'Skipped',count(*) FILTER(WHERE refusal IS NOT NULL)) FROM import_post_reactions))
 FROM totals;
