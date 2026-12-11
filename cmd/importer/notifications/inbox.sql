CREATE TEMP TABLE import_inbox_resolved ON COMMIT DROP AS
 SELECT n.id,n.state,n.created_at,n.recipient,n.purpose,n.type_id,
  jsonb_build_object('refs',mapped.refs
   ||CASE WHEN m.message_id IS NULL THEN '{}' ELSE jsonb_build_object('messages',jsonb_build_array(m.message_id)) END
   ||CASE WHEN updates.target_id IS NULL THEN '{}' ELSE jsonb_build_object('rooms',jsonb_build_array(updates.target_id)) END)
   ||CASE WHEN n.outcome IS NULL THEN '{}' ELSE jsonb_build_object('outcome',n.outcome) END payload,
  CASE WHEN n.refusal IS NOT NULL THEN n.refusal
   WHEN NULLIF(n.message_event,'') IS NOT NULL AND m.message_id IS NULL THEN 'unmapped_message'
   WHEN mapped.missing THEN 'unmapped_reference'
   WHEN n.purpose='space_communication_updates' AND updates.target_id IS NULL THEN 'missing_updates_room' END refusal
 FROM import_inbox n LEFT JOIN import_message_ids m ON m.event_id=NULLIF(n.message_event,'')
 CROSS JOIN LATERAL (
  SELECT COALESCE(jsonb_object_agg(kind,ids),'{}') refs,COALESCE(bool_or(missing),false) missing
  FROM (
   SELECT kind,jsonb_agg(id ORDER BY CASE WHEN kind='actors' THEN first_position END,id) FILTER(WHERE id IS NOT NULL) ids,
    bool_or(id IS NULL) missing
   FROM (
    SELECT r.kind,e.id,min(r.position) first_position
    FROM ROWS FROM (jsonb_to_recordset(n.refs) AS (kind text,family text,id uuid)) WITH ORDINALITY AS r(kind,family,id,position)
    LEFT JOIN import_entity_ids b ON b.source_table=CASE WHEN r.kind='actors' THEN 'space' ELSE r.family END AND b.source_id=r.id
    LEFT JOIN entity e ON e.id=CASE WHEN r.kind IN ('actors','organizations') THEN COALESCE(b.target_id,r.id) ELSE b.target_id END
    GROUP BY r.kind,e.id
   ) refs GROUP BY kind
  ) groups
 ) mapped
 LEFT JOIN import_rooms updates ON n.purpose='space_communication_updates'
  AND updates.parent_id=(mapped.refs#>>'{spaces,0}')::uuid AND updates.kind='updates' AND updates.refusal IS NULL;

-- FC3: allocate an event number and a version-5 identity without an outbox or delivery row.
CREATE TEMP TABLE import_inbox_written ON COMMIT DROP AS
 WITH numbered AS MATERIALIZED (
  SELECT n.*,nextval(pg_get_serial_sequence('outbox','id')) event_number
  FROM (SELECT * FROM import_inbox_resolved WHERE refusal IS NULL ORDER BY created_at,id) n
 ), hashed AS (
  SELECT n.*,substring(digest(uuid_send(recipient)||convert_to(event_number::text||':'||purpose,'UTF8'),'sha1') FOR 16) hash
  FROM numbered n
 ), keyed AS MATERIALIZED (
  SELECT h.*,encode(set_byte(set_byte(hash,6,(get_byte(hash,6)&15)|80),8,(get_byte(hash,8)&63)|128),'hex')::uuid target_id
  FROM hashed h
 ), written AS (
  INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,state,created_at)
   SELECT target_id,recipient,event_number,type_id,payload,state,created_at FROM keyed
   RETURNING id,recipient_id,created_at
 ) SELECT k.id source_id,w.id,w.recipient_id,w.created_at FROM written w JOIN keyed k ON k.target_id=w.id;

CREATE TEMP TABLE import_inbox_pruned ON COMMIT DROP AS
 WITH ranked AS (
  SELECT n.*,row_number() OVER(PARTITION BY recipient_id ORDER BY created_at DESC,id DESC) rank
  FROM import_inbox_written n
 ), removed AS (
  DELETE FROM notification n USING ranked r
  WHERE (n.created_at,n.id)=(r.created_at,r.id)
   AND (r.created_at<transaction_timestamp()-make_interval(days=>$2::integer)
     OR r.rank>$3::integer)
  RETURNING r.source_id)
 SELECT source_id FROM removed;

DECLARE import_inbox_report CURSOR FOR SELECT jsonb_build_object(
 'NOT04',jsonb_build_object('Read',(SELECT count(*) FROM import_inbox),'Written',(SELECT count(*) FROM import_inbox_written),
  'Skipped',(SELECT count(*) FROM import_inbox_resolved WHERE refusal IS NOT NULL),'Refusals',
  COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',n,'IDs',ids))
  FROM (SELECT refusal,count(*) n,jsonb_agg(id ORDER BY id) ids FROM import_inbox_resolved WHERE refusal IS NOT NULL GROUP BY refusal) reasons),'{}')),
 'notification/retained',jsonb_build_object('Written',(SELECT count(*) FROM import_inbox_written)-(SELECT count(*) FROM import_inbox_pruned)),
 'notification/pruned',jsonb_build_object('Written',(SELECT count(*) FROM import_inbox_pruned),
  'AlteredIDs',ARRAY(SELECT source_id FROM import_inbox_pruned ORDER BY source_id)));
