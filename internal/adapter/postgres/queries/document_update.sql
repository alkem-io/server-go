-- name: UpdateDocument :one
-- updateDocument: the About text; for a WOPI document also its content file's name with the type's extension, as legacy
-- renamed both (collabora.document.service.ts:499-513), the name the moved wopi-service reports; the content update policy
-- fact; the document's updated_at. Counts the document, 0 when id is not one.
WITH doc AS MATERIALIZED (
 SELECT d.id,d.content_file_id,public.document_engine(d.doc_type)='wopi' AS wopi,
  cfg.options#>>ARRAY['document_types',d.doc_type::text,'extensions_by_mime',f.mime] AS extension
 FROM document d CROSS JOIN entity_type_config cfg LEFT JOIN file f ON f.id=d.content_file_id
 WHERE d.id=sqlc.arg(id)::uuid AND cfg.entity_type='document'
), profiled AS (
 UPDATE profile p SET display_name=COALESCE(sqlc.narg(display_name)::text,p.display_name),
  tagline=COALESCE(sqlc.narg(tagline)::text,p.tagline),description=COALESCE(sqlc.narg(description)::text,p.description),
  location=COALESCE(sqlc.narg(location)::jsonb,p.location),updated_at=now()
 FROM doc WHERE p.entity_id=doc.id
  AND num_nonnulls(sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,sqlc.narg(location)::jsonb)>0
 RETURNING p.entity_id
), renamed AS (
 UPDATE file f SET name=sqlc.narg(display_name)::text||COALESCE(doc.extension,'')
 FROM doc WHERE f.id=doc.content_file_id AND doc.wopi AND sqlc.narg(display_name)::text IS NOT NULL
 RETURNING f.id
), policy AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT doc.id,'document','content_update',ROW('string',NULL,NULL,sqlc.narg(policy)::text)::public.authz_scalar
 FROM doc WHERE sqlc.narg(policy)::text IS NOT NULL
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value
 RETURNING entity_id
), touched AS (
 UPDATE document d SET updated_at=now() FROM doc WHERE d.id=doc.id RETURNING d.id
), entity_touched AS (
 UPDATE entity e SET updated_at=now() FROM doc WHERE e.id=doc.id RETURNING e.id
)
SELECT count(*)::bigint FROM doc
 WHERE (SELECT count(*) FROM profiled)+(SELECT count(*) FROM renamed)+(SELECT count(*) FROM policy)
  +(SELECT count(*) FROM touched)+(SELECT count(*) FROM entity_touched)>=0;

-- name: ClearCollaborationPreview :exec
-- A preview settings change detaches a whiteboard or memo preview. The offer after commit draws it again as a new file;
-- the closing room's cleanup releases the old one.
UPDATE document SET preview_file_id=NULL,preview_retry_at=NULL,updated_at=now()
WHERE id=sqlc.arg(id)::uuid AND public.document_engine(doc_type)='yjs'
 AND (preview_file_id IS NOT NULL OR preview_retry_at IS NOT NULL);
