-- name: DocumentUploadTarget :one
SELECT public.document_engine(d.doc_type)::text AS engine,d.doc_type,d.content_file_id,
 ((d.wopi_lock IS NOT NULL AND d.wopi_lock_expires_at>now()) IS TRUE)::boolean AS locked,
 current.content_hash AS previous,current.bucket_id,
 COALESCE(current.size,0)::bigint AS size,COALESCE(current.mime,'')::text AS mime,
 COALESCE(CASE WHEN sqlc.arg(new_mime)::text<>current.mime THEN p.display_name||
  COALESCE(cfg.options#>>ARRAY['document_types',d.doc_type::text,'extensions_by_mime',sqlc.arg(new_mime)::text],'') END,'')::text AS new_name,
 COALESCE(p.display_name,'')::text AS display_name,COALESCE(bucket.max_file_size,0)::bigint AS max_size
FROM document d CROSS JOIN entity_type_config cfg
LEFT JOIN profile p ON p.entity_id=d.id
LEFT JOIN file current ON current.id=d.content_file_id
LEFT JOIN storage_bucket bucket ON bucket.entity_id=current.bucket_id
WHERE d.id=sqlc.arg(id)::uuid AND cfg.entity_type='document';

-- name: AttachDocumentContent :one
-- Only creation attaches a new content file and its owner. Zero-byte Office placeholders have no initialized body.
WITH assigned AS (
 UPDATE document d SET content_file_id=f.id,content_version=CASE WHEN f.size>0 THEN 1 ELSE 0 END,updated_at=now()
 FROM file f JOIN blob b ON b.content_hash=f.content_hash AND b.committed AND b.size=f.size
 WHERE d.id=sqlc.arg(id)::uuid AND f.id=sqlc.arg(file)::uuid RETURNING d.id
), attached AS (
 UPDATE file f SET attachment_state='attached',owner_entity_id=a.id FROM assigned a
 WHERE f.id=sqlc.arg(file)::uuid AND f.bucket_id=entity_bucket(a.id) AND (f.owner_entity_id IS NULL OR f.owner_entity_id=a.id)
 RETURNING f.id,f.content_hash,f.mime,f.size,f.content_metadata
), touched AS (
 UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM assigned)
)
SELECT id,content_hash,mime,size,content_metadata FROM attached;
