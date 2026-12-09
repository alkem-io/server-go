-- name: DocumentPDFSource :one
-- A document's kind, its engine, its stored content and its name, the input of its one PDF path.
SELECT d.doc_type::text AS doc_type,public.document_engine(d.doc_type)::text AS engine,d.content_file_id,
 COALESCE(p.display_name,'')::text AS display_name
FROM document d LEFT JOIN profile p ON p.entity_id=d.id WHERE d.id=sqlc.arg(id);
