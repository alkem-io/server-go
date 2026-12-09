-- MSG01: UUIDv7 time bits come from the captured event. Native room timestamps follow source order.
CREATE TEMP TABLE import_history ON COMMIT DROP AS
 WITH typed AS (
  SELECT s.*,b.target_id scope_id,s.sender actor_id,m.source_id file_id,
   CASE WHEN s.relation_type IN ('m.replace','m.annotation') THEN COALESCE(s.relates_to,s.content#>>'{m.relates_to,event_id}')
     WHEN s.type='m.room.redaction' THEN s.relates_to ELSE s.reply_to END relation_event,
   CASE WHEN s.relation_type='m.thread' THEN COALESCE(s.relates_to,s.content#>>'{m.relates_to,event_id}') END root_event,
   CASE WHEN s.type='m.reaction' THEN 'reaction' WHEN s.type='m.room.redaction' THEN 'redaction'
    WHEN s.type='m.room.message' AND s.relation_type='m.replace' THEN 'replace'
    WHEN s.type='m.sticker' OR s.type='m.room.message' AND s.content->>'msgtype' IN ('m.image','m.file','m.audio','m.video') THEN 'media'
    WHEN s.type='m.room.message' AND (s.content->>'msgtype'='m.text' OR s.redacted) THEN 'text' END kind
  FROM jsonb_to_recordset($1::jsonb->'events') s(room_id uuid,event_id text,type text,ts bigint,ordering bigint,sender uuid,
    content jsonb,relates_to text,relation_type text,reply_to text,falling_back jsonb,redacted boolean,media_key text,refusal text)
  JOIN import_entity_ids b ON b.source_table='room' AND b.source_id=s.room_id
  LEFT JOIN import_history_media m ON m.event_id=s.event_id
 ), prepared AS (
  SELECT *,CASE WHEN kind='text' OR kind='media' THEN CASE WHEN relation_event IS NOT NULL THEN 'reply' END
   ELSE kind END relation_kind,
   CASE WHEN kind='media' AND file_id IS NOT NULL AND NOT redacted THEN uuidv7() END locator_id,
   CASE WHEN ts BETWEEN 1 AND 281474976710655 THEN (lpad(to_hex(ts),12,'0')||substring(encode(uuid_send(uuidv7()),'hex') FROM 13))::uuid END id
  FROM typed
 )
 SELECT *,COALESCE(refusal,CASE
   WHEN id IS NULL THEN 'invalid_timestamp'
   WHEN actor_id IS NULL THEN 'unmapped_sender'
   WHEN kind IS NULL THEN 'unmapped_kind'
   WHEN relation_type='m.thread' AND (root_event IS NULL OR kind NOT IN ('text','media')) THEN 'invalid_thread_carrier'
   WHEN content#>'{m.relates_to,is_falling_back}' IS NOT NULL
    AND (root_event IS NULL OR jsonb_typeof(falling_back) IS DISTINCT FROM 'boolean') THEN 'invalid_falling_back'
   WHEN kind='media' AND file_id IS NULL AND NOT redacted THEN 'unmapped_media'
   WHEN kind IN ('replace','reaction','redaction') AND relation_event IS NULL THEN 'missing_relation_target'
   WHEN kind='reaction' AND NOT redacted AND content#>>'{m.relates_to,key}' IS NULL THEN 'missing_reaction_key'
  END) rejected
 FROM prepared;
