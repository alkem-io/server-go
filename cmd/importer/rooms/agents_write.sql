CREATE TEMP TABLE import_room_agents ON COMMIT DROP AS
 WITH mapped AS (
 SELECT s.*,r.id owner_id,r.kind,a.id agent_id,
  COALESCE(m.reply_root_id,m.id) root_id
 FROM jsonb_to_recordset($1::jsonb) s(room_id uuid,thread_id text,external_ref text,contributor uuid)
 LEFT JOIN import_entity_ids b ON b.source_table='room' AND b.source_id=s.room_id
 LEFT JOIN room r ON r.id=b.target_id LEFT JOIN agent a ON a.id=s.contributor
 LEFT JOIN import_message_ids key ON key.event_id=s.thread_id AND key.room_id=r.id
 LEFT JOIN message m ON m.id=key.message_id
 )
 SELECT *,CASE WHEN owner_id IS NULL THEN 'unmapped_room' WHEN agent_id IS NULL THEN 'unmapped_agent'
  WHEN kind NOT IN ('direct','group') AND root_id IS NULL THEN 'unmapped_thread'
  WHEN count(*) OVER(PARTITION BY room_id,CASE WHEN kind NOT IN ('direct','group') THEN root_id END)>1 THEN 'ambiguous_binding' END refusal
 FROM mapped;

INSERT INTO room_agent(room_id,agent_id,external_ref)
 SELECT owner_id,agent_id,external_ref FROM import_room_agents WHERE refusal IS NULL AND kind IN ('direct','group');
INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id,external_ref)
 SELECT owner_id,root_id,agent_id,external_ref FROM import_room_agents WHERE refusal IS NULL AND kind NOT IN ('direct','group');

DECLARE import_room_agents_report CURSOR FOR WITH totals AS (
 SELECT count(*) n,count(*) FILTER(WHERE refusal IS NULL) written,count(*) FILTER(WHERE refusal IS NOT NULL) skipped
 FROM import_room_agents
), reasons AS (
 SELECT refusal,count(*) n,jsonb_agg(room_id ORDER BY room_id) ids FROM import_room_agents WHERE refusal IS NOT NULL GROUP BY refusal
)
 SELECT jsonb_build_object('MSG01/agent_bindings',jsonb_build_object('Read',t.n,'Written',t.written,'Skipped',t.skipped,
  'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',n,'IDs',ids)) FROM reasons),'{}')))
 FROM totals t;
