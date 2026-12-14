-- The seeded document editing fact carries the real legacy policy.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT document_id,'document','content_update',ROW('string',NULL,NULL,policy)::authz_scalar
 FROM import_documents WHERE document_id IS NOT NULL AND policy IN ('owner','admins','contributors')
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=excluded.value;

INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT d.document_id,t.id,d.preview,(SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-updater')
 FROM import_documents d CROSS JOIN attribute_type t
 WHERE d.document_id IS NOT NULL AND jsonb_typeof(d.preview)='object' AND d.preview ? 'mode'
  AND t.namespace='core' AND t.name='preview_settings'
 ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value,updated_by=excluded.updated_by;

UPDATE document d SET draft_expires_at=s.draft FROM import_documents s
 WHERE s.document_id=d.id AND s.draft IS NOT NULL;
UPDATE document d SET content_file_id=r."File",content_version=r."Order"
 FROM import_file_refs r JOIN file f ON f.id=r."File"
 WHERE r."Owner"=d.id AND r."Slot"='version'
  AND (document_engine(d.doc_type)<>'yjs' OR EXISTS(
   SELECT FROM import_document_rewrites w WHERE w.document_id=d.id AND w.applied));
UPDATE document d SET preview_file_id=v.file_id FROM import_file_slots v WHERE v.owner=d.id AND v.slot='preview';

UPDATE import_signing s SET refusal='unavailable_signed_pdf'
 WHERE s.refusal IS NULL AND NOT EXISTS(SELECT FROM import_file_refs r WHERE r."ID"=s.id AND r."Slot"='signed_pdf');
INSERT INTO attestation(id,kind_id,subject_entity_id,subject_hash,issuer_actor_id,format,payload_file_id,claims,status,issued_at)
 SELECT s.id,t.id,s.document_id,decode(s.digest,'hex'),s.actor_id,'pades',r."File",COALESCE(s.evidence,'{}'),'valid',s.issued_at
 FROM import_signing s JOIN import_file_refs r ON r."ID"=s.id AND r."Slot"='signed_pdf'
 CROSS JOIN attribute_type t WHERE s.refusal IS NULL AND t.namespace='trust' AND t.name='content_signature';

DECLARE import_documents_report CURSOR FOR WITH all_bodies AS (
 SELECT d.id,CASE WHEN d.document_id IS NULL THEN 'unmapped_document'
   WHEN d.policy IS NOT NULL AND d.policy NOT IN ('owner','admins','contributors') THEN 'unmapped_editing_policy'
   WHEN d.locator IS NULL AND d.policy IS NULL THEN 'missing_office_backing_file'
   WHEN d.file_id IS NULL THEN 'invalid_snapshot_locator'
   WHEN d.version<0 THEN 'invalid_snapshot_version'
   WHEN n.content_file_id IS NULL THEN COALESCE(w.refusal,'unavailable_snapshot') END refusal
 FROM import_documents d LEFT JOIN document n ON n.id=d.document_id
 LEFT JOIN import_document_rewrites w ON w.document_id=d.document_id
), all_rows AS (
 SELECT id,refusal FROM all_bodies UNION ALL SELECT id,refusal FROM import_signing
 UNION ALL SELECT s.document_id,CASE WHEN n.content_file_id IS NULL THEN COALESCE(w.refusal,'unavailable_snapshot') END
  FROM import_document_bytes s JOIN document n ON n.id=s.document_id
  LEFT JOIN import_document_rewrites w ON w.document_id=s.document_id
), reasons AS (
 SELECT refusal,count(*) n,jsonb_agg(id ORDER BY id) ids FROM all_rows WHERE refusal IS NOT NULL GROUP BY refusal
)
 SELECT jsonb_build_object('FIL03',jsonb_build_object(
   'Read',(SELECT count(*) FROM all_rows),
   'Written',(SELECT count(*) FROM all_rows WHERE refusal IS NULL),
   'Skipped',(SELECT count(*) FROM all_rows WHERE refusal IS NOT NULL),
   'Refusals',COALESCE((SELECT jsonb_object_agg(refusal,jsonb_build_object('Count',n,'IDs',ids)) FROM reasons),'{}')),
  'FIL02/bucket_limits',jsonb_build_object('Read',(SELECT count(*) FROM import_bucket_norm),
   'Written',(SELECT count(*) FROM import_bucket_norm WHERE mime_differs OR size_differs),
   'AlteredIDs',ARRAY(SELECT id FROM import_bucket_norm WHERE mime_differs OR size_differs ORDER BY id)));
