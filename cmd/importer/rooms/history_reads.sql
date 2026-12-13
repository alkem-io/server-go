-- A read marker retains its exact anchor or rewinds to the latest imported message before it.
CREATE INDEX ON import_history_admitted(room_id,ordering DESC,event_id DESC);
CREATE TEMP TABLE import_history_reads ON COMMIT DROP AS
 WITH mapped AS (
  SELECT x.*,b.target_id scope_id,COALESCE(anchor.id,prior.id) message_id,prior.id IS NOT NULL reanchored,
   e.id reader,t.id kind_id,
   jsonb_strip_nulls(jsonb_build_object('room',x.room_id,'kind',x.kind,'actor',x.source_actor,
    'stream',x.stream_id,'thread',x.thread_id,'event',x.event_id))::text source_key,
   CASE WHEN x.thread_id IS NULL THEN 'unthreaded' WHEN x.thread_id='main' THEN 'main'
        WHEN root.id IS NOT NULL THEN 'root:'||root.id::text END category
  FROM jsonb_to_recordset($1::jsonb->'reads') x(room_id uuid,event_id text,kind text,actor_id uuid,
   source_actor text,thread_id text,read_ms bigint,stream_id bigint,marked_ordering bigint)
  JOIN import_entity_ids b ON b.source_table='room' AND b.source_id=x.room_id
  LEFT JOIN import_history_admitted thread ON (thread.event_id,thread.room_id)=(x.thread_id,x.room_id)
  LEFT JOIN message root ON root.id=thread.id AND root.reply_root_id IS NULL AND COALESCE(root.relation_kind,'reply')='reply'
  LEFT JOIN import_history_admitted exact ON (exact.event_id,exact.room_id)=(x.event_id,x.room_id)
  LEFT JOIN message anchor ON anchor.id=exact.id AND
   (x.thread_id IS NULL OR x.thread_id='main' AND anchor.reply_root_id IS NULL OR root.id IN (anchor.id,anchor.reply_root_id))
  LEFT JOIN LATERAL (
   SELECT h.id FROM import_history_admitted h
   WHERE anchor.id IS NULL AND h.room_id=x.room_id AND h.ordering<=x.marked_ordering
    AND (x.thread_id IS NULL OR x.thread_id='main' AND h.reply_root_id IS NULL OR root.id IN (h.id,h.reply_root_id))
   ORDER BY h.ordering DESC,h.event_id DESC LIMIT 1
  ) prior ON true
  LEFT JOIN entity e ON e.id=x.actor_id
  LEFT JOIN attribute_type t ON t.namespace='native' AND t.kind='message'
   AND t.name=CASE x.kind WHEN 'm.read' THEN 'receipt' WHEN 'm.read.private' THEN 'private_receipt' WHEN 'm.fully_read' THEN 'fully_read' END
 )
 SELECT x.room_id,x.scope_id,x.event_id,x.kind,x.actor_id,x.message_id,x.reader,x.kind_id,x.category,x.source_key,
   x.read_ms,x.stream_id,x.reanchored,CASE WHEN x.message_id IS NULL AND x.marked_ordering IS NULL THEN 'unmapped_read_event'
    WHEN x.category IS NULL THEN 'unmapped_read_thread'
    WHEN x.message_id IS NULL THEN 'no_prior_imported_message'
    WHEN x.reader IS NULL THEN 'unmapped_reader' WHEN x.kind_id IS NULL THEN 'unmapped_read_kind'
   END rejection
 FROM mapped x;

-- A merged room can store only one read marker for a reader and thread. Carry the last
-- event in the contiguous prefix read in the respective source histories.
CREATE TEMP TABLE import_read_marker_writes ON COMMIT DROP AS
WITH merged_scopes AS (
 SELECT target_id scope_id FROM import_rooms WHERE refusal IS NULL AND id<>target_id GROUP BY target_id
), source_marks AS (
 SELECT DISTINCT ON (r.scope_id,r.room_id,r.reader,r.kind,r.kind_id,r.category)
  r.scope_id,r.room_id,r.reader,r.kind,r.kind_id,r.category,r.source_key,r.reanchored,
  h.ordering marked,h.native_ts marked_ts,max(r.read_ms) OVER source_room read_ms,max(r.stream_id) OVER source_room stream_id
 FROM import_history_reads r JOIN merged_scopes USING(scope_id)
 JOIN import_history_admitted h ON h.id=r.message_id
 WHERE r.rejection IS NULL
 WINDOW source_room AS (PARTITION BY r.scope_id,r.room_id,r.reader,r.kind,r.kind_id,r.category)
 ORDER BY r.scope_id,r.room_id,r.reader,r.kind,r.kind_id,r.category,h.ordering DESC,r.stream_id DESC,r.source_key
), mark_keys AS (
 SELECT scope_id,reader,kind,kind_id,category,max(read_ms) read_ms,max(stream_id) stream_id,max(marked_ts) latest_marked
 FROM source_marks GROUP BY scope_id,reader,kind,kind_id,category
), candidates AS (
 SELECT k.*,h.id message_id,h.native_ts,s.source_key,s.reanchored OR h.native_ts<k.latest_marked reanchored,
  bool_and(coalesce(h.ordering<=s.marked,false)) OVER (
   PARTITION BY k.scope_id,k.reader,k.kind,k.category ORDER BY h.native_ts) read_prefix
 FROM mark_keys k JOIN import_history_admitted h ON h.scope_id=k.scope_id
 LEFT JOIN source_marks s ON (s.scope_id,s.reader,s.kind,s.kind_id,s.category,s.room_id)=
  (k.scope_id,k.reader,k.kind,k.kind_id,k.category,h.room_id)
 WHERE (k.category='unthreaded' OR k.category='main' AND h.reply_root_id IS NULL
      OR k.category IN ('root:'||h.id::text,'root:'||h.reply_root_id::text))
)
SELECT scope_id,reader,kind,kind_id,category,read_ms,stream_id,message_id,source_key,reanchored,false merged
 FROM import_history_reads r WHERE rejection IS NULL AND NOT EXISTS(SELECT FROM merged_scopes m WHERE m.scope_id=r.scope_id)
UNION ALL (SELECT DISTINCT ON (scope_id,reader,kind,category)
 scope_id,reader,kind,kind_id,category,read_ms,stream_id,message_id,source_key,reanchored,true
 FROM candidates WHERE read_prefix ORDER BY scope_id,reader,kind,category,native_ts DESC);

INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,reply_root_id,payload,created_at)
 SELECT r.scope_id,ts.latest+row_number() OVER(PARTITION BY r.scope_id ORDER BY r.stream_id,r.kind,r.reader),
  r.kind_id,r.reader,CASE WHEN r.kind<>'m.read' THEN r.reader END,
  CASE WHEN r.kind='m.fully_read' THEN r.kind ELSE
    CASE WHEN r.kind='m.read' THEN r.reader::text||'|' ELSE '' END||r.kind||'|'||r.category END,
  r.message_id,CASE WHEN r.kind='m.fully_read' THEN 'fully_read' ELSE 'receipt' END,
  CASE WHEN r.category LIKE 'root:%' THEN substring(r.category FROM 6)::uuid END,
  jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array(r.reader),'subjects','[]'::jsonb))
   || CASE WHEN r.kind='m.fully_read' THEN '{}' ELSE jsonb_build_object('category',r.category) END,
  COALESCE(to_timestamp(r.read_ms/1000.0),transaction_timestamp())
 FROM import_read_marker_writes r
 CROSS JOIN LATERAL (SELECT max(origin_server_ts) latest FROM message WHERE scope_id=r.scope_id) ts;

-- Preserve the legacy pin in the native per-actor tag state, including its numeric display order when supplied.
CREATE TEMP TABLE import_favourites ON COMMIT DROP AS
 SELECT x.actor_id,m.target_id room_id,jsonb_strip_nulls(jsonb_build_object('order',x."order")) tag,
   CASE WHEN u.id IS NULL THEN 'unmapped_actor' WHEN r.id IS NULL THEN 'unmapped_room' END refusal
 FROM jsonb_to_recordset($1::jsonb->'favourites') x(room_id uuid,actor_id uuid,"order" jsonb)
 LEFT JOIN "user" u ON u.id=x.actor_id
 LEFT JOIN import_entity_ids m ON m.source_table='room' AND m.source_id=x.room_id
 LEFT JOIN room r ON r.id=m.target_id;
INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT DISTINCT ON (f.actor_id,f.room_id) f.actor_id,f.actor_id,k.id,f.room_id::text,jsonb_build_object('tags',jsonb_build_object('m.favourite',f.tag))
 FROM import_favourites f CROSS JOIN attribute_type k
 WHERE f.refusal IS NULL AND k.namespace='native' AND k.name='room_tags' AND k.kind='actor_state'
 ORDER BY f.actor_id,f.room_id,(f.tag->>'order')::numeric NULLS LAST;

DECLARE import_history_report CURSOR FOR WITH event_counts AS (
 SELECT count(*) n,count(m.message_id) written
 FROM import_history h LEFT JOIN import_message_ids m USING(event_id)
), reasons AS (
 SELECT COALESCE(h.rejected,'unmapped_relation') reason,count(*) n,array_agg(h.event_id ORDER BY h.event_id) keys
 FROM import_history h LEFT JOIN import_message_ids m USING(event_id) WHERE m.message_id IS NULL GROUP BY 1
), read_outcomes AS (
 SELECT r.source_key,w.source_key IS NOT NULL AND r.rejection IS NULL consumed,
  CASE WHEN r.rejection IS NOT NULL THEN r.rejection
   WHEN w.source_key IS NULL THEN 'no_contiguous_read_prefix'
   WHEN w.source_key<>r.source_key THEN 'merged_source_read_marker' END rejection
 FROM import_history_reads r LEFT JOIN import_read_marker_writes w
  ON (r.scope_id,r.reader,r.kind_id,r.category)=(w.scope_id,w.reader,w.kind_id,w.category)
   AND (w.merged OR r.source_key=w.source_key)
), receipt_counts AS (
 SELECT count(*) n,(SELECT count(*) FROM import_read_marker_writes) written FROM import_history_reads
)
 SELECT jsonb_build_object(
  'MSG01',jsonb_build_object('Read',e.n,'Written',e.written,'Skipped',e.n-e.written,
   'Refusals',COALESCE((SELECT jsonb_object_agg(reason,jsonb_build_object('Count',n,'SourceEventKeys',keys)) FROM reasons),'{}')),
  'MSG01/timestamps_adjusted',(SELECT jsonb_build_object('Written',count(*),'SourceEventKeys',array_agg(event_id ORDER BY event_id))
   FROM import_history_admitted WHERE native_ts<>ts),
  'MSG01/polls_not_imported_by_design',jsonb_build_object('Read',$1::jsonb->'polls_omitted','Skipped',$1::jsonb->'polls_omitted'),
  'MSG01/parked_sender',(SELECT jsonb_build_object('Written',count(*),'AlteredIDs',array_agg(id ORDER BY id))
   FROM parked_actor WHERE reason='legacy message sender absent'),
  'FIL04/message_media',(SELECT jsonb_build_object(
   'Read',count(*),'Written',count(m.message_id) FILTER(WHERE removed.id IS NULL),
   'Skipped',count(*)-count(m.message_id) FILTER(WHERE removed.id IS NULL),
   'Refusals',jsonb_build_object('unavailable_locator',jsonb_build_object(
    'Count',count(removed.id),'SourceEventKeys',array_agg(removed.event_id ORDER BY removed.event_id) FILTER(WHERE removed.id IS NOT NULL))))
   FROM import_history h LEFT JOIN import_message_ids m USING(event_id)
   LEFT JOIN import_removed_message_media removed ON removed.id=m.message_id WHERE h.kind='media'),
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
  'EXT01/unmapped_rooms',jsonb_build_object('Skipped',jsonb_array_length($1::jsonb->'unknown_rooms'),
   'SkippedIDs',$1::jsonb->'unknown_rooms','FailureReasons',$1::jsonb->'unknown_room_reasons'),
  'MSG01/read_state/source_consumed',(SELECT jsonb_build_object('Read',count(*)) FROM read_outcomes WHERE consumed),
  'MSG01/read_state/reanchored',(SELECT jsonb_build_object('Written',count(*),'SourceEventKeys',array_agg(source_key ORDER BY source_key))
   FROM import_read_marker_writes WHERE reanchored),
  'MSG01/read_state',jsonb_build_object('Read',r.n,'Written',r.written,'Skipped',r.n-r.written,
    'Refusals',COALESCE((SELECT jsonb_object_agg(rejection,jsonb_build_object('Count',n,'SourceEventKeys',keys)) FROM (
     SELECT rejection,count(*) n,array_agg(source_key ORDER BY source_key) keys FROM read_outcomes WHERE rejection IS NOT NULL GROUP BY rejection) refusals),'{}')))
 FROM event_counts e,receipt_counts r;
