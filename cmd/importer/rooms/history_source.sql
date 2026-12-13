-- EXT01: alias and event-envelope admission from the same Synapse capture.
WITH wanted AS (
 SELECT source_id,target_id FROM jsonb_to_recordset($1::jsonb) w(source_id uuid,target_id uuid)
), source_aliases AS (
 SELECT w.source_id,w.target_id,min(r.room_id) external_id,min(substring(a.room_alias FROM 39)) homeserver,
  count(DISTINCT r.room_id)=1 AND count(DISTINCT substring(a.room_alias FROM 39))=1 unambiguous
 FROM wanted w JOIN room_aliases a ON split_part(a.room_alias,':',1)='#'||w.source_id::text
 JOIN rooms r ON r.room_id=a.room_id
 WHERE w.target_id IS NOT NULL
 GROUP BY w.source_id,w.target_id
), alias_counts AS (
 -- Known membership exclusions do not claim a history. Every other Core alias must resolve to the same admitted room.
 SELECT a.room_id external_id,count(DISTINCT split_part(a.room_alias,':',1)) aliases
 FROM room_aliases a LEFT JOIN wanted x ON x.target_id IS NULL AND split_part(a.room_alias,':',1)='#'||x.source_id::text
 WHERE a.room_alias~'^#[0-9a-f-]{36}:' AND x.source_id IS NULL
 GROUP BY a.room_id
), unique_rooms AS (
 SELECT min(a.source_id::text)::uuid room_id,a.external_id,min(a.homeserver) homeserver
 FROM source_aliases a JOIN alias_counts c USING(external_id) WHERE a.unambiguous
 GROUP BY a.external_id,c.aliases
 HAVING count(DISTINCT a.target_id)=1 AND count(DISTINCT a.homeserver)=1 AND count(*)=c.aliases
), unmapped_rooms AS (
 SELECT w.source_id,CASE WHEN a.source_id IS NULL THEN 'missing_synapse_alias'
  WHEN NOT a.unambiguous THEN 'ambiguous_synapse_alias' ELSE 'shared_synapse_history' END reason
 FROM wanted w LEFT JOIN source_aliases a USING(source_id)
 LEFT JOIN unique_rooms r ON a.unambiguous AND a.external_id=r.external_id
 WHERE w.target_id IS NOT NULL AND r.room_id IS NULL
), timeline AS (
 SELECT r.room_id,e.event_id,e.type,e.origin_server_ts ts,e.stream_ordering ordering,
   -- polls stay available as raw read-marker positions only.
   e.type IN ('org.matrix.msc3381.poll.start','org.matrix.msc3381.poll.response') omitted_poll,
   substring(e.sender FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid sender,
   j.json::jsonb->'content' content,
   COALESCE(rel.relates_to_id,
     CASE WHEN e.type='m.room.redaction' THEN COALESCE(j.json::jsonb->>'redacts',j.json::jsonb#>>'{content,redacts}') END) relates_to,
   COALESCE(rel.relation_type,j.json::jsonb#>>'{content,m.relates_to,rel_type}') relation_type,
   -- MSG-ELEMENT-THREADS: the rich-reply target and the falling-back flag, independent of the m.thread root.
   j.json::jsonb#>>'{content,m.relates_to,m.in_reply_to,event_id}' reply_to,
   j.json::jsonb#>'{content,m.relates_to,is_falling_back}' falling_back,
   EXISTS(SELECT FROM redactions d JOIN events x ON x.event_id=d.event_id AND x.room_id=e.room_id
    WHERE d.redacts=e.event_id AND NOT x.outlier AND x.rejection_reason IS NULL
     AND NOT EXISTS(SELECT FROM rejections bad WHERE bad.event_id=x.event_id)) redacted,
   (SELECT l.media_id FROM local_media_repository l
     WHERE j.json::jsonb#>>'{content,url}'='mxc://'||r.homeserver||'/'||l.media_id) media_key,
   CASE WHEN j.json IS NULL OR j.room_id IS DISTINCT FROM e.room_id OR e.processed IS DISTINCT FROM true
     OR j.json::jsonb->>'type' IS DISTINCT FROM e.type THEN 'invalid_event_envelope' END refusal
 FROM unique_rooms r JOIN events e ON e.room_id=r.external_id
 LEFT JOIN event_json j ON j.event_id=e.event_id LEFT JOIN event_relations rel ON rel.event_id=e.event_id
 WHERE e.state_key IS NULL AND NOT e.outlier AND e.rejection_reason IS NULL
  AND NOT EXISTS(SELECT FROM state_events s WHERE s.event_id=e.event_id)
  AND NOT EXISTS(SELECT FROM rejections x WHERE x.event_id=e.event_id)
  AND NOT COALESCE((j.internal_metadata::jsonb->>'soft_failed')::boolean,false)
), reads AS (
 SELECT r.room_id,l.event_id,l.receipt_type kind,substring(l.user_id FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid actor_id,
   l.user_id source_actor,l.thread_id,(l.data::jsonb->>'ts')::bigint read_ms,l.stream_id,r.external_id
 FROM unique_rooms r JOIN receipts_linearized l ON l.room_id=r.external_id
 UNION ALL
 SELECT r.room_id,d.content::jsonb->>'event_id','m.fully_read',substring(d.user_id FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid,
   d.user_id,NULL,NULL,d.stream_id,r.external_id
 FROM unique_rooms r JOIN room_account_data d ON d.room_id=r.external_id
 WHERE d.account_data_type='m.fully_read'
)
SELECT jsonb_build_object(
 'unknown_rooms',ARRAY(SELECT source_id FROM unmapped_rooms ORDER BY source_id),
 'unknown_room_reasons',(SELECT jsonb_object_agg(source_id,reason) FROM unmapped_rooms),
 'events',COALESCE((SELECT jsonb_agg(to_jsonb(t)-'omitted_poll') FROM timeline t WHERE NOT t.omitted_poll),'[]'),
 'polls_omitted',(SELECT count(*) FROM timeline WHERE omitted_poll),
 -- R2-IMP-CONVERSATION-ADMIN: each room's creator, the sender of its m.room.create
 'creators',COALESCE((SELECT jsonb_agg(jsonb_build_object('room_id',u.room_id,'creator',
   substring(e.sender FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid))
  FROM unique_rooms u JOIN events e ON e.room_id=u.external_id
  WHERE e.type='m.room.create' AND NOT e.outlier AND e.rejection_reason IS NULL),'[]'),
 'reads',COALESCE((SELECT jsonb_agg((to_jsonb(r)-'external_id')||jsonb_build_object('marked_ordering',mark.stream_ordering))
  -- A second join to unique_rooms here is quadratic in the rooms: the planner expects one.
  FROM reads r LEFT JOIN events mark ON (mark.event_id,mark.room_id)=(r.event_id,r.external_id)),'[]'),
 'favourites',COALESCE((SELECT jsonb_agg(jsonb_build_object('room_id',r.room_id,'actor_id',
   substring(t.user_id FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid,
   'order',CASE WHEN jsonb_typeof(t.content::jsonb->'order')='number' THEN t.content::jsonb->'order' END))
  FROM room_tags t LEFT JOIN unique_rooms r ON r.external_id=t.room_id WHERE t.tag='m.favourite'
   AND EXISTS(SELECT FROM room_aliases a WHERE a.room_id=t.room_id AND a.room_alias~'^#[0-9a-f-]{36}:')),'[]'),
 'staging_refs',CASE WHEN jsonb_array_length($2::jsonb)>0 THEN ARRAY(
  SELECT DISTINCT split_part(j.json::jsonb#>>'{content,url}','/',4) FROM event_json j
  WHERE j.json::jsonb#>>'{content,url}' LIKE 'mxc://%'
   AND $2::jsonb ? split_part(j.json::jsonb#>>'{content,url}','/',4)) ELSE ARRAY[]::text[] END);
