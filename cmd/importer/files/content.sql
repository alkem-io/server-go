UPDATE profile p SET description=r.value FROM import_uri_values r WHERE r.family='profile' AND r.owner=p.entity_id;
UPDATE entity_attribute a SET value=r.value::jsonb FROM import_uri_values r
 WHERE r.family='entity_attribute' AND (r.owner,r.id)=(a.entity_id,a.attribute_type_id);
UPDATE choice c SET description=r.value::jsonb->>'description',settings=r.value::jsonb->'settings'
 FROM import_uri_values r WHERE r.family='choice' AND r.id=c.id;
UPDATE post p SET response_defaults=r.value::jsonb FROM import_uri_values r WHERE r.family='post' AND r.id=p.id;
UPDATE space s SET settings=r.value::jsonb FROM import_uri_values r WHERE r.family='space' AND r.id=s.id;
UPDATE choice_set s SET settings=r.value::jsonb FROM import_uri_values r WHERE r.family='choice_set' AND r.id=s.id;
UPDATE membership_request m SET answers=(
 SELECT jsonb_agg(jsonb_build_object('question',COALESCE(q.value,a.question),'value',COALESCE(r.value,a.value),'sort_order',a.sort_order)
  ORDER BY a.sort_order)
 FROM import_request_answers a LEFT JOIN import_uri_values r
  ON r.family='membership_request' AND (r.owner,r.id)=(a.request_id,a.source_id)
 LEFT JOIN import_uri_values q ON q.family='membership_question' AND (q.owner,q.id)=(a.request_id,a.source_id)
 WHERE a.request_id=m.id)
WHERE EXISTS(SELECT FROM import_uri_values r WHERE r.family IN ('membership_request','membership_question') AND r.owner=m.id);
UPDATE ai_persona a SET config=r.value::jsonb FROM import_uri_values r WHERE r.family='ai_persona' AND r.id=a.id;
DELETE FROM link l USING import_uri_values r
 WHERE r.family='link' AND r.id=l.id AND r.value=''
  AND NOT EXISTS(SELECT FROM message m WHERE m.media_locator_id=l.id);
UPDATE link l SET uri=r.value FROM import_uri_values r WHERE r.family='link' AND r.id=l.id AND r.value<>'';
UPDATE link l SET title=r.value FROM import_uri_values r WHERE r.family='link_title' AND r.id=l.id;
UPDATE link l SET description=r.value FROM import_uri_values r WHERE r.family='link_description' AND r.id=l.id;
UPDATE link l SET file_id=c.file_id FROM import_uri_matches c
 WHERE c.family='link' AND c.id=l.id AND c.file_id IS NOT NULL AND starts_with(l.uri,'/api/files/'||c.file_id::text)
  AND substring(l.uri FROM 48 FOR 1) IN ('','?','#');

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT DISTINCT owner,file_id FROM import_uri_matches WHERE file_id IS NOT NULL ON CONFLICT DO NOTHING;

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT w.document_id,f.id FROM import_document_rewrites w
 CROSS JOIN LATERAL jsonb_to_recordset(w.assets) a(source_id uuid)
 JOIN import_file_destinations d ON (d.source_id,d.owner_id)=(a.source_id,w.document_id)
 JOIN file f ON f.id=d.file_id WHERE w.applied ON CONFLICT DO NOTHING;

DECLARE import_uri_report CURSOR FOR SELECT jsonb_build_object('FIL02/content_refs',
 jsonb_build_object('Read',count(*),'Written',count(c.file_id),'Skipped',count(*)-count(c.file_id),
  'Refusals',jsonb_build_object('unavailable_file',jsonb_build_object('Count',count(*)-count(c.file_id),
   'IDs',COALESCE(jsonb_agg(DISTINCT c.id) FILTER(WHERE c.file_id IS NULL),'[]')))),
 'FIL03/whiteboard_locators',(SELECT jsonb_build_object('Read',COALESCE(sum((counts->>'live')::bigint),0),
  'Skipped',COALESCE(sum((counts->>'locatorless')::bigint+(counts->>'missingFile')::bigint
   +COALESCE((counts->>'absentBytes')::bigint,0)),0)+COALESCE(sum(w.owner_file_unavailable),0))
  FROM import_document_rewrites w WHERE w.document_id IS NOT NULL AND w.source_table='whiteboard'),
 'FIL02/link_uploads',(SELECT jsonb_build_object('Read',count(*),'Written',count(l.file_id),
   'Skipped',count(*)-count(l.file_id)) FROM import_uri_matches c LEFT JOIN link l ON l.id=c.id WHERE c.family='link'),
 'FIL02/content_copies',jsonb_build_object('Written',count(DISTINCT c.file_id) FILTER(WHERE c.file_id<>c.source_id),
  'AlteredIDs',ARRAY(SELECT DISTINCT file_id FROM import_uri_matches WHERE file_id<>source_id ORDER BY file_id)))
 || COALESCE((SELECT jsonb_object_agg('FIL02/'||f.family||'_removed_refs',
  jsonb_build_object('Read',f.n,'Written',f.n,'Refusals',f.reasons))
  FROM (SELECT family,sum(n) n,jsonb_object_agg(reason,jsonb_build_object('Count',n,'IDs',ids)) reasons
   FROM (SELECT family,refusal reason,count(*) n,jsonb_agg(DISTINCT owner) ids
    FROM import_uri_matches m WHERE refusal IS NOT NULL
     AND (family<>'link' OR NOT EXISTS(SELECT FROM link l WHERE l.id=m.id))
    GROUP BY family,refusal) missing GROUP BY family) f),'{}')
 || (SELECT jsonb_object_agg('FIL03/'||f.label||'_rehome',jsonb_build_object(
  'Read',r.n,'Written',r.written,'Skipped',r.skipped,'Refusals',r.refusals))
  FROM (VALUES ('whiteboard','whiteboard'),('memo','memo'),('callout_contribution_defaults','starting_board')) f(source_table,label)
  CROSS JOIN LATERAL (
   SELECT count(*) n,count(*) FILTER(WHERE w.applied) written,count(w.refusal) skipped,
    COALESCE((SELECT jsonb_object_agg(reason,jsonb_build_object('Count',n,'IDs',ids)) FROM (
     SELECT x.refusal reason,count(*) n,jsonb_agg(x.document_id ORDER BY x.document_id) ids
     FROM import_document_rewrites x WHERE x.source_table=f.source_table AND x.document_id IS NOT NULL
      AND x.refusal IS NOT NULL GROUP BY x.refusal) errors),'{}') refusals
   FROM import_document_rewrites w WHERE w.source_table=f.source_table AND w.document_id IS NOT NULL
  ) r)
 -- Removed references by reason, with the document IDs in the private receipt.
 -- Skipped references stay in a snapshot that was not published (SkippedIDs).
 || (SELECT jsonb_object_agg('FIL03/'||f.label||'_removed_image_refs',jsonb_build_object(
  'Read',r.n,'Written',r.written,'Skipped',r.n-r.written,'SkippedIDs',r.skipped,'Refusals',jsonb_build_object(
   'source_record_absent',jsonb_build_object('Count',r.records,'IDs',r.record_ids),
   'source_bytes_absent',jsonb_build_object('Count',r.bytes,'IDs',r.bytes_ids),
   'owner_file_unavailable',jsonb_build_object('Count',r.no_owner_file,'IDs',r.no_owner_file_ids),
   'unused_managed_locator',jsonb_build_object('Count',r.unused,'IDs',r.unused_ids))))
  FROM (VALUES ('whiteboard','whiteboard'),('memo','memo'),('callout_contribution_defaults','starting_board')) f(source_table,label)
  CROSS JOIN LATERAL (SELECT COALESCE(sum(x.records+x.bytes+x.no_owner_file+x.unused),0) n,COALESCE(sum(x.records+x.bytes+x.no_owner_file+x.unused) FILTER(WHERE x.applied),0) written,
   COALESCE(sum(x.records),0) records,COALESCE(sum(x.bytes),0) bytes,COALESCE(sum(x.no_owner_file),0) no_owner_file,COALESCE(sum(x.unused),0) unused,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE NOT x.applied),'[]') skipped,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.records>0),'[]') record_ids,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.bytes>0),'[]') bytes_ids,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.no_owner_file>0),'[]') no_owner_file_ids,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.unused>0),'[]') unused_ids
   FROM (SELECT w.document_id,w.applied,COALESCE((w.counts->>'missingFile')::bigint,0) records,
     COALESCE((w.counts->>'absentBytes')::bigint,0) bytes,w.owner_file_unavailable no_owner_file,
     COALESCE((w.counts->>'unused')::bigint,0)+w.unused_managed_locator unused
    FROM import_document_rewrites w WHERE w.source_table=f.source_table AND w.document_id IS NOT NULL) x
   WHERE x.records+x.bytes+x.no_owner_file+x.unused>0) r)
FROM import_uri_matches c;
