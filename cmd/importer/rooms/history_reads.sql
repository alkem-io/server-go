-- Retain an exact anchor or rewind to the last imported one.
CREATE INDEX ON import_history_admitted(scope_id,ordering DESC,event_id DESC);
CREATE TEMP TABLE import_history_reads ON COMMIT DROP AS
 WITH mapped AS (
  SELECT x.*,COALESCE(anchor.id,prior.message_id) message_id,prior.message_id IS NOT NULL reanchored,
   e.id reader,t.id kind_id,
   jsonb_strip_nulls(jsonb_build_object('room',x.room_id,'kind',x.kind,'actor',x.source_actor,
    'stream',x.stream_id,'thread',x.thread_id,'event',x.event_id))::text source_key,
   CASE WHEN x.thread_id IS NULL THEN 'unthreaded' WHEN x.thread_id='main' THEN 'main'
        WHEN root.id IS NOT NULL THEN 'root:'||root.id::text END category
  FROM jsonb_to_recordset($1::jsonb->'reads') x(room_id uuid,event_id text,kind text,actor_id uuid,
   source_actor text,thread_id text,read_ms bigint,stream_id bigint,marked_ordering bigint)
  LEFT JOIN import_message_ids thread ON (thread.event_id,thread.room_id)=(x.thread_id,x.room_id)
  LEFT JOIN message root ON root.id=thread.message_id AND root.reply_root_id IS NULL AND COALESCE(root.relation_kind,'reply')='reply'
  LEFT JOIN import_message_ids exact ON (exact.event_id,exact.room_id)=(x.event_id,x.room_id)
  LEFT JOIN message anchor ON anchor.id=exact.message_id AND
   (x.thread_id IS NULL OR x.thread_id='main' AND anchor.reply_root_id IS NULL OR root.id IN (anchor.id,anchor.reply_root_id))
  LEFT JOIN LATERAL (
   SELECT carried.message_id FROM import_history_admitted h
   JOIN import_message_ids carried ON carried.event_id=h.event_id AND carried.room_id=h.scope_id
   WHERE anchor.id IS NULL AND h.scope_id=x.room_id AND h.ordering<=x.marked_ordering
    AND (x.thread_id IS NULL OR x.thread_id='main' AND h.reply_root_id IS NULL OR root.id IN (h.id,h.reply_root_id))
   ORDER BY h.ordering DESC,h.event_id DESC LIMIT 1
  ) prior ON true
  LEFT JOIN entity e ON e.id=x.actor_id
  LEFT JOIN attribute_type t ON t.namespace='native' AND t.kind='message'
   AND t.name=CASE x.kind WHEN 'm.read' THEN 'receipt' WHEN 'm.read.private' THEN 'private_receipt' WHEN 'm.fully_read' THEN 'fully_read' END
 )
 SELECT x.room_id,x.event_id,x.kind,x.actor_id,x.message_id,x.reader,x.kind_id,x.category,x.source_key,
   x.read_ms,x.stream_id,x.reanchored,CASE WHEN x.message_id IS NULL AND x.marked_ordering IS NULL THEN 'unmapped_read_event'
    WHEN x.category IS NULL THEN 'unmapped_read_thread'
    WHEN x.message_id IS NULL THEN 'no_prior_imported_message'
    WHEN x.reader IS NULL THEN 'unmapped_reader' WHEN x.kind_id IS NULL THEN 'unmapped_read_kind'
   END rejection
 FROM mapped x;

INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,reply_root_id,payload,created_at)
 SELECT r.room_id,ts.latest+row_number() OVER(PARTITION BY r.room_id ORDER BY r.stream_id,r.kind,r.reader),
  r.kind_id,r.reader,CASE WHEN r.kind<>'m.read' THEN r.reader END,
  CASE WHEN r.kind='m.fully_read' THEN r.kind ELSE
    CASE WHEN r.kind='m.read' THEN r.reader::text||'|' ELSE '' END||r.kind||'|'||r.category END,
  r.message_id,CASE WHEN r.kind='m.fully_read' THEN 'fully_read' ELSE 'receipt' END,
  CASE WHEN r.category LIKE 'root:%' THEN substring(r.category FROM 6)::uuid END,
  jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array(r.reader),'subjects','[]'::jsonb))
   || CASE WHEN r.kind='m.fully_read' THEN '{}' ELSE jsonb_build_object('category',r.category) END,
  COALESCE(to_timestamp(r.read_ms/1000.0),transaction_timestamp())
 FROM import_history_reads r
 CROSS JOIN LATERAL (SELECT max(origin_server_ts) latest FROM message WHERE scope_id=r.room_id) ts
 WHERE r.rejection IS NULL;

-- Preserve the legacy pin in the native per-actor tag state, including its numeric display order when supplied.
CREATE TEMP TABLE import_favourites ON COMMIT DROP AS
 SELECT x.actor_id,m.target_id room_id,jsonb_strip_nulls(jsonb_build_object('order',x."order")) tag,
   CASE WHEN u.id IS NULL THEN 'unmapped_actor' WHEN r.id IS NULL THEN 'unmapped_room' END refusal
 FROM jsonb_to_recordset($1::jsonb->'favourites') x(room_id uuid,actor_id uuid,"order" jsonb)
 LEFT JOIN "user" u ON u.id=x.actor_id
 LEFT JOIN import_entity_ids m ON m.source_table='room' AND m.source_id=x.room_id
 LEFT JOIN room r ON r.id=m.target_id;
INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT f.actor_id,f.actor_id,k.id,f.room_id::text,jsonb_build_object('tags',jsonb_build_object('m.favourite',f.tag))
 FROM import_favourites f CROSS JOIN attribute_type k
 WHERE f.refusal IS NULL AND k.namespace='native' AND k.name='room_tags' AND k.kind='actor_state';

DECLARE import_history_report CURSOR FOR WITH event_counts AS (
 SELECT count(*) n,count(m.message_id) written
 FROM import_history h LEFT JOIN import_message_ids m USING(event_id)
), reasons AS (
 SELECT COALESCE(h.rejected,'unmapped_relation') reason,count(*) n,array_agg(h.event_id ORDER BY h.event_id) keys
 FROM import_history h LEFT JOIN import_message_ids m USING(event_id) WHERE m.message_id IS NULL GROUP BY 1
), receipt_counts AS (
 SELECT count(*) n,count(*) FILTER(WHERE rejection IS NULL) written FROM import_history_reads
)
 SELECT jsonb_build_object(
  'MSG01',jsonb_build_object('Read',e.n,'Written',e.written,'Skipped',e.n-e.written,
   'Refusals',COALESCE((SELECT jsonb_object_agg(reason,jsonb_build_object('Count',n,'SourceEventKeys',keys)) FROM reasons),'{}')),
  'MSG01/timestamps_adjusted',(SELECT jsonb_build_object('Written',count(*),'SourceEventKeys',array_agg(event_id ORDER BY event_id))
   FROM import_history_admitted WHERE native_ts<>ts),
  'MSG01/polls_not_imported_by_design',jsonb_build_object('Read',$1::jsonb->'polls_omitted','Skipped',$1::jsonb->'polls_omitted'),
  'MSG01/parked_sender',(SELECT jsonb_build_object('Written',count(*),'AlteredIDs',array_agg(id ORDER BY id))
   FROM parked_actor WHERE reason='legacy message sender absent'),
  'FIL04/message_media',(SELECT jsonb_build_object('Read',count(*),'Written',count(m.message_id),
  'Skipped',count(*)-count(m.message_id)) FROM import_history h LEFT JOIN import_message_ids m USING(event_id) WHERE h.kind='media'),
 'FIL04/message_copies',(SELECT jsonb_build_object('Written',count(DISTINCT h.file_id),
  'AlteredIDs',array_agg(DISTINCT h.file_id ORDER BY h.file_id))
  FROM import_history_admitted h JOIN import_history_media m USING(event_id)
  WHERE h.locator_id IS NOT NULL AND h.file_id<>m.source_id),
  'MSG02/group_creator',(SELECT jsonb_build_object('Read',count(*),'Written',count(creator),'Skipped',count(*)-count(creator),
   'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',n)) FROM (
    SELECT refusal,count(*) n FROM import_room_creators WHERE refusal IS NOT NULL GROUP BY refusal) r),'{}'))
   FROM import_room_creators),
  'MSG02/group_creator_admin',(SELECT jsonb_build_object('Read',count(*),'Written',count(credential_id),
   'Skipped',count(*)-count(credential_id),'Refusals',CASE WHEN count(*)>count(credential_id)
    THEN jsonb_build_object('creator_not_member',jsonb_build_object('Count',count(*)-count(credential_id))) ELSE '{}'::jsonb END)
   FROM import_room_creators WHERE creator IS NOT NULL),
  'EXT01',jsonb_build_object('Read',e.n+r.n,'Written',e.written+r.written,'Skipped',e.n+r.n-e.written-r.written),
  'MSG02/favourites',(SELECT jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE refusal IS NULL),
   'Skipped',count(*) FILTER(WHERE refusal IS NOT NULL),'Refusals',COALESCE((
   SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',n))
    FROM (SELECT refusal,count(*) n FROM import_favourites WHERE refusal IS NOT NULL GROUP BY refusal) f),'{}'))
   FROM import_favourites),
  'EXT01/unmapped_rooms',jsonb_build_object('Skipped',jsonb_array_length($1::jsonb->'unknown_rooms'),'SkippedIDs',$1::jsonb->'unknown_rooms'),
  'MSG01/read_state/reanchored',(SELECT jsonb_build_object('Written',count(*),'SourceEventKeys',array_agg(source_key ORDER BY source_key))
   FROM import_history_reads WHERE reanchored AND rejection IS NULL),
  'MSG01/read_state',jsonb_build_object('Read',r.n,'Written',r.written,'Skipped',r.n-r.written,
    'Refusals',COALESCE((SELECT jsonb_object_agg(rejection,jsonb_build_object('Count',n,'SourceEventKeys',keys)) FROM (
     SELECT rejection,count(*) n,array_agg(source_key ORDER BY source_key) keys FROM import_history_reads WHERE rejection IS NOT NULL GROUP BY rejection) refusals),'{}')))
 FROM event_counts e,receipt_counts r;
