WITH refs AS (
 SELECT d.id "ID",d.document_id "Owner",d.bucket "Bucket",d.file_id "File",NULL::uuid "Creator",
   'version' "Slot",greatest(d.version,1) "Order",e.created_at "CreatedAt",
   CASE WHEN n.doc_type IN ('office_text','office_sheet','office_slides','office_drawing') THEN 'collabora_content' ELSE 'attachment' END "CarrierKind"
 FROM import_documents d JOIN entity e ON e.id=d.document_id JOIN document n ON n.id=d.document_id
 WHERE d.file_id IS NOT NULL AND d.version>=0
 UNION ALL
 SELECT s.id,s.document_id,s.bucket,s.file_id,s.actor_id,'signed_pdf',NULL,s.created_at,'attachment'
 FROM import_signing s WHERE refusal IS NULL
)
SELECT COALESCE(jsonb_agg(to_jsonb(r)||jsonb_build_object('URI','/api/files/'||r."File",'Area','FIL03/file_refs')),'[]')
FROM refs r;
