-- Native history, not legacy preview/cache counts.
-- Alias codec: legacy matrix-adapter fe45fdba internal/core/domain/idmapper.go.
-- Timeline kinds: native matrixclient/timeline_events.go:111-112; redacted headers remain history.
WITH wanted AS (
 SELECT DISTINCT value::uuid source_room_id FROM jsonb_array_elements_text(__ROOM_IDS__::jsonb)
), mapping AS (
 SELECT w.source_room_id,COALESCE(array_agg(DISTINCT a.room_id) FILTER(WHERE a.room_id IS NOT NULL),'{}') external_rooms
 FROM wanted w LEFT JOIN room_aliases a ON split_part(a.room_alias,':',1)='#'||w.source_room_id::text
 GROUP BY w.source_room_id
), matched AS (
 SELECT m.*,m.external_rooms[1] external_room_id,
  EXISTS(SELECT FROM rooms r WHERE r.room_id=m.external_rooms[1]) external_found,
  (SELECT count(DISTINCT split_part(a.room_alias,':',1)) FROM room_aliases a
   WHERE a.room_id=m.external_rooms[1]
    AND a.room_alias ~ '^#[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}:') uuid_aliases
 FROM mapping m
), timeline AS (
 SELECT m.source_room_id,e.event_id,e.type,e.origin_server_ts,e.processed,
  j.json::jsonb doc,j.room_id json_room_id,
  EXISTS(SELECT FROM redactions r JOIN events x ON x.event_id=r.event_id AND x.room_id=e.room_id
   WHERE r.redacts=e.event_id AND NOT x.outlier AND x.rejection_reason IS NULL
    AND NOT EXISTS(SELECT FROM rejections z WHERE z.event_id=x.event_id)) redacted
 FROM matched m JOIN events e ON cardinality(m.external_rooms)=1 AND e.room_id=m.external_room_id
 LEFT JOIN event_json j ON j.event_id=e.event_id
 WHERE e.state_key IS NULL AND NOT EXISTS(SELECT FROM state_events s WHERE s.event_id=e.event_id)
  AND NOT e.outlier AND e.rejection_reason IS NULL
  AND NOT EXISTS(SELECT FROM rejections r WHERE r.event_id=e.event_id)
  AND NOT COALESCE((j.internal_metadata::jsonb->>'soft_failed')::boolean,false)
), classified AS (
 SELECT *,CASE
  WHEN doc IS NULL OR json_room_id IS DISTINCT FROM external_room_id OR processed IS DISTINCT FROM true
   OR doc->>'type' IS DISTINCT FROM type OR origin_server_ts IS NULL THEN 'UNKNOWN_EVENT_RECORD'
  WHEN type='m.room.message' AND (redacted OR doc->'content'->>'msgtype'='m.text'
    OR doc->'content'->>'msgtype' IN ('m.image','m.file','m.audio','m.video')) THEN 'MESSAGE'
  WHEN type='m.sticker' THEN 'MESSAGE'
  WHEN type IN ('m.reaction','m.room.redaction') THEN 'RELATION'
  -- Only messages, reactions and read markers are
  -- history; legacy poll events are not, so they neither make nor block a room's history verdict.
  WHEN type IN ('org.matrix.msc3381.poll.start','org.matrix.msc3381.poll.response') THEN 'NOT_HISTORY'
  ELSE 'UNKNOWN_EVENT_KIND' END event_class
 FROM timeline JOIN matched USING(source_room_id)
), totals AS (
 SELECT source_room_id,count(*) FILTER(WHERE event_class='MESSAGE') message_events,
  count(*) FILTER(WHERE event_class='RELATION') relation_events,
  count(*) FILTER(WHERE event_class LIKE 'UNKNOWN%') unknown_events
 FROM classified GROUP BY source_room_id
)
SELECT COALESCE(jsonb_agg(jsonb_build_object(
 'source_room_id',m.source_room_id,'external_room_id',m.external_room_id,
 'message_events',COALESCE(t.message_events,0),'relation_events',COALESCE(t.relation_events,0),
 'unknown_events',COALESCE(t.unknown_events,0),
 'has_admitted_history',CASE WHEN cardinality(m.external_rooms)<>1 OR NOT m.external_found OR m.uuid_aliases<>1
  OR COALESCE(t.unknown_events,0)>0 OR (COALESCE(t.message_events,0)=0 AND COALESCE(t.relation_events,0)>0)
  THEN NULL ELSE COALESCE(t.message_events,0)>0 END,
 'code',CASE WHEN cardinality(m.external_rooms)=0 THEN 'UNKNOWN_EXTERNAL_ROOM'
  WHEN cardinality(m.external_rooms)<>1 OR m.uuid_aliases<>1 THEN 'UNKNOWN_SHARED_ALIAS'
  WHEN NOT m.external_found THEN 'UNKNOWN_DANGLING_EXTERNAL_ROOM'
  WHEN COALESCE(t.unknown_events,0)>0 THEN 'UNKNOWN_EVENT'
  WHEN COALESCE(t.message_events,0)=0 AND COALESCE(t.relation_events,0)>0 THEN 'UNKNOWN_RELATION_WITHOUT_MESSAGE'
  WHEN COALESCE(t.message_events,0)>0 THEN 'HISTORY' ELSE 'EXAMINED_EMPTY' END)
 ORDER BY m.source_room_id),'[]'::jsonb)
FROM matched m LEFT JOIN totals t USING(source_room_id);
