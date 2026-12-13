-- A row whose subject, scope or (source-present) actor is not in the import is refused with its reason.
CREATE TEMP TABLE import_activity_refused ON COMMIT DROP AS
 SELECT a.id,CASE WHEN NOT EXISTS(SELECT FROM entity e WHERE e.id=a.subject) THEN 'subject/'||a.type
 WHEN NOT EXISTS(SELECT FROM import_activity_roots r WHERE r.scope=a.scope) THEN 'scope/'||a.type
 ELSE 'actor/'||a.type END reason,a.source_subject,a.source_scope,a.actor FROM import_activity a
 WHERE NOT EXISTS(SELECT FROM entity e WHERE e.id=a.subject) OR NOT EXISTS(SELECT FROM import_activity_roots r WHERE r.scope=a.scope)
 OR NOT EXISTS(SELECT FROM entity e WHERE e.id=a.actor);
-- A message reference is the native message of the source Matrix event, published by the history import in
-- import_message_ids (MSG2 correspondence); one with no native message is counted.
INSERT INTO activity(row_id,id,type,actor_id,subject_id,scope_id,root_id,payload,visibility,created_at) OVERRIDING SYSTEM VALUE
 SELECT a.row_id,a.id,a.type,a.actor,a.subject,a.scope,r.root,jsonb_build_object('refs',jsonb_build_object(
 'actors',jsonb_build_array(a.actor),'subjects',jsonb_build_array(a.subject)))
 ||CASE WHEN m.message_id IS NOT NULL THEN jsonb_build_object('message_id',m.message_id) ELSE '{}' END,
 a.visibility,a.created_at
 FROM import_activity a JOIN import_activity_roots r ON r.scope=a.scope
 LEFT JOIN import_message_ids m ON m.event_id=a.message
 WHERE NOT EXISTS(SELECT FROM import_activity_refused x WHERE x.id=a.id);
SELECT setval(pg_get_serial_sequence('activity','row_id'),GREATEST((SELECT max(row_id) FROM activity),1));
-- Area key ACTV01 (spine contract); per-kind detail under ACTV01/<type>.
DECLARE import_activity_report CURSOR FOR WITH refused AS (
 SELECT id,reason,split_part(reason,'/',1) family,
  CASE split_part(reason,'/',1) WHEN 'subject' THEN source_subject WHEN 'scope' THEN source_scope ELSE actor END reference_id
 FROM import_activity_refused
 UNION ALL SELECT id,'orphaned','collaboration',collaboration
 FROM jsonb_to_recordset($1::jsonb->'orphaned') o(id uuid,collaboration uuid)
)
SELECT COALESCE(jsonb_object_agg(k,v),'{}') FROM (
 SELECT 'ACTV01' k,jsonb_build_object('Read',(SELECT count(*) FROM import_activity)+jsonb_array_length($1::jsonb->'orphaned'),
 'Written',(SELECT count(*) FROM import_activity a WHERE NOT EXISTS(SELECT FROM import_activity_refused x WHERE x.id=a.id)),
 'Skipped',(SELECT count(*) FROM refused),
  'ReferenceFailures',(SELECT jsonb_agg(jsonb_build_object('source_id',id,'family',family,'reference_id',reference_id) ORDER BY id) FROM refused),
  'Refusals',COALESCE((SELECT jsonb_object_agg(reason,jsonb_build_object('Count',n,'IDs',ids)) FROM (
 SELECT reason,count(*) n,jsonb_agg(id ORDER BY id) ids FROM refused GROUP BY reason) r),'{}')) v
 UNION ALL SELECT 'ACTV01/'||type,jsonb_build_object('Read',count(*),'Written',count(*) FILTER (WHERE NOT EXISTS(
 SELECT FROM import_activity_refused x WHERE x.id=a.id))) FROM import_activity a GROUP BY type
 UNION ALL SELECT 'ACTV01/message_ref_unmapped',jsonb_build_object('Skipped',count(*),'SkippedIDs',jsonb_agg(a.id ORDER BY a.id),
  'ReferenceFailures',jsonb_agg(jsonb_build_object('source_id',a.id,'family','message','event_key',a.message) ORDER BY a.id))
 FROM import_activity a WHERE a.message IS NOT NULL AND NOT EXISTS(SELECT FROM import_message_ids m WHERE m.event_id=a.message)
 AND NOT EXISTS(SELECT FROM import_activity_refused x WHERE x.id=a.id) HAVING count(*)>0) r;
