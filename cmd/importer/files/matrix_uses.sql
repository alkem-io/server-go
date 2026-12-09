-- FIL04/S30: only an admitted media occurrence owns the file. Local URLs in text remain pointers.
INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT h.file_id,h.scope_id,entity_bucket(h.scope_id),to_timestamp(h.ts/1000.0),'matrix_media'
 FROM import_history_admitted h WHERE h.locator_id IS NOT NULL;

INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT p[2]::uuid,h.scope_id,entity_bucket(h.scope_id),to_timestamp(h.ts/1000.0),'matrix_text'
 FROM import_history_admitted h
 CROSS JOIN LATERAL (SELECT CASE WHEN h.kind='replace' THEN h.content->'m.new_content' ELSE h.content END content) b
 CROSS JOIN LATERAL (VALUES (b.content->>'body'),(b.content->>'formatted_body')) t(value)
 CROSS JOIN import_legacy_locator l CROSS JOIN LATERAL regexp_matches(t.value,l.pattern,'g') p
 WHERE h.kind IN ('text','replace') AND NOT h.redacted;
