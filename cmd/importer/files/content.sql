CREATE TEMP TABLE import_uri_matches ON COMMIT DROP AS
 SELECT c.*,u.owns_file,CASE WHEN u.owns_file THEN d.file_id ELSE f.id END file_id
 FROM import_uri_carriers c
 JOIN (SELECT DISTINCT source_id,owner_id,carrier_kind,owns_file FROM import_file_uses) u
  ON (u.source_id,u.owner_id,u.carrier_kind)=(c.source_id,c.owner,c.carrier_kind)
 LEFT JOIN import_file_destinations d ON (d.source_id,d.owner_id)=(c.source_id,c.owner)
 LEFT JOIN file f ON f.id=c.source_id AND NOT u.owns_file;

CREATE TEMP TABLE import_uri_values ON COMMIT DROP AS
 WITH RECURSIVE replacements AS (
  SELECT src.*,row_number() OVER(PARTITION BY family,owner,id ORDER BY owns_file DESC,old_token) n FROM (
   SELECT DISTINCT family,owner,id,value,owns_file,old_token,
    CASE WHEN old_token=locator THEN '(?='||quoted.token||')'||l.pattern ELSE quoted.token END match_pattern,
    replace(replace(old_token,locator,'/api/files/'||file_id),'\','\\') new_token
   FROM import_uri_matches CROSS JOIN import_legacy_locator l
   CROSS JOIN LATERAL (SELECT regexp_replace(old_token,'([\\\[\]().*+?^$|{}])','\\\1','g') token) quoted
   WHERE file_id IS NOT NULL
  ) src
 ), patch AS (
  SELECT family,owner,id,n,regexp_replace(value,match_pattern,new_token,'g') value FROM replacements WHERE n=1
  UNION ALL
  SELECT p.family,p.owner,p.id,r.n,regexp_replace(p.value,r.match_pattern,r.new_token,'g')
  FROM patch p JOIN replacements r USING(family,owner,id) WHERE r.n=p.n+1
 )
 SELECT DISTINCT ON(family,owner,id) family,owner,id,value FROM patch ORDER BY family,owner,id,n DESC;

UPDATE profile p SET description=r.value FROM import_uri_values r WHERE r.family='profile' AND r.owner=p.entity_id;
UPDATE entity_attribute a SET value=r.value::jsonb FROM import_uri_values r
 WHERE r.family='entity_attribute' AND (r.owner,r.id)=(a.entity_id,a.attribute_type_id);
UPDATE choice c SET description=r.value::jsonb->>'description',settings=r.value::jsonb->'settings'
 FROM import_uri_values r WHERE r.family='choice' AND r.id=c.id;
UPDATE post p SET response_defaults=r.value::jsonb FROM import_uri_values r WHERE r.family='post' AND r.id=p.id;
UPDATE space s SET settings=r.value::jsonb FROM import_uri_values r WHERE r.family='space' AND r.id=s.id;
UPDATE choice_set s SET settings=r.value::jsonb FROM import_uri_values r WHERE r.family='choice_set' AND r.id=s.id;
UPDATE membership_request m SET answers=(
 SELECT jsonb_agg(jsonb_build_object('question',a.question,'value',COALESCE(r.value,a.value),'sort_order',a.sort_order)
  ORDER BY a.sort_order)
 FROM import_request_answers a LEFT JOIN import_uri_values r
  ON r.family='membership_request' AND (r.owner,r.id)=(a.request_id,a.source_id)
 WHERE a.request_id=m.id)
WHERE EXISTS(SELECT FROM import_uri_values r WHERE r.family='membership_request' AND r.owner=m.id);
UPDATE ai_persona a SET config=r.value::jsonb FROM import_uri_values r WHERE r.family='ai_persona' AND r.id=a.id;
UPDATE link l SET uri=r.value FROM import_uri_values r WHERE r.family='link' AND r.id=l.id;
UPDATE link l SET description=r.value FROM import_uri_values r WHERE r.family='link_description' AND r.id=l.id;
UPDATE link l SET file_id=c.file_id FROM import_uri_matches c
 WHERE c.family='link' AND c.owns_file AND c.id=l.id AND c.file_id IS NOT NULL;

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT DISTINCT owner,file_id FROM import_uri_matches WHERE owns_file AND file_id IS NOT NULL ON CONFLICT DO NOTHING;

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT w.document_id,f.id FROM import_document_rewrites w
 CROSS JOIN LATERAL jsonb_to_recordset(w.assets) a(source_id uuid)
 JOIN import_file_destinations d ON (d.source_id,d.owner_id)=(a.source_id,w.document_id)
 JOIN file f ON f.id=d.file_id WHERE w.applied ON CONFLICT DO NOTHING;

DECLARE import_uri_report CURSOR FOR SELECT jsonb_build_object('FIL02/content_refs',
 jsonb_build_object('Read',count(*),'Written',count(c.file_id),'Skipped',count(*)-count(c.file_id),
  'Refusals',jsonb_build_object('unavailable_file',jsonb_build_object('Count',count(*)-count(c.file_id),
   'IDs',COALESCE(jsonb_agg(DISTINCT c.source_id) FILTER(WHERE c.file_id IS NULL),'[]')))),
 'FIL03/whiteboard_locators',(SELECT jsonb_build_object('Read',COALESCE(sum((counts->>'live')::bigint),0),
  'Skipped',COALESCE(sum((counts->>'locatorless')::bigint+(counts->>'missingFile')::bigint
   +COALESCE((counts->>'absentBytes')::bigint,0)),0))
  FROM import_document_rewrites w WHERE w.document_id IS NOT NULL AND w.source_table='whiteboard'),
 'FIL02/link_uploads',(SELECT jsonb_build_object('Read',count(*),'Written',count(l.file_id),
   'Skipped',count(*)-count(l.file_id)) FROM import_uri_matches c JOIN link l ON l.id=c.id WHERE c.family='link' AND c.owns_file),
 'FIL02/content_copies',jsonb_build_object('Written',count(DISTINCT c.file_id) FILTER(WHERE c.owns_file AND c.file_id<>c.source_id),
  'AlteredIDs',ARRAY(SELECT DISTINCT file_id FROM import_uri_matches WHERE owns_file AND file_id<>source_id ORDER BY file_id)))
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
 -- References the preparer removed because their file can never exist, by reason; the IDs are the documents altered.
 -- Skipped references stay in a snapshot that was not published (SkippedIDs).
 || (SELECT jsonb_object_agg('FIL03/'||f.label||'_removed_image_refs',jsonb_build_object(
  'Read',r.n,'Written',r.written,'Skipped',r.n-r.written,'SkippedIDs',r.skipped,'Refusals',jsonb_build_object(
   'source_record_absent',jsonb_build_object('Count',r.records,'IDs',r.record_ids),
   'source_bytes_absent',jsonb_build_object('Count',r.bytes,'IDs',r.bytes_ids))))
  FROM (VALUES ('whiteboard','whiteboard'),('memo','memo'),('callout_contribution_defaults','starting_board')) f(source_table,label)
  CROSS JOIN LATERAL (SELECT COALESCE(sum(x.records+x.bytes),0) n,COALESCE(sum(x.records+x.bytes) FILTER(WHERE x.applied),0) written,
   COALESCE(sum(x.records),0) records,COALESCE(sum(x.bytes),0) bytes,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE NOT x.applied),'[]') skipped,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.records>0),'[]') record_ids,
   COALESCE(jsonb_agg(x.document_id ORDER BY x.document_id) FILTER(WHERE x.bytes>0),'[]') bytes_ids
   FROM (SELECT w.document_id,w.applied,COALESCE((w.counts->>'missingFile')::bigint,0) records,
     COALESCE((w.counts->>'absentBytes')::bigint,0) bytes
    FROM import_document_rewrites w WHERE w.source_table=f.source_table AND w.document_id IS NOT NULL) x
   WHERE x.records+x.bytes>0) r)
FROM import_uri_matches c;
