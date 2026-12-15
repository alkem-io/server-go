INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT h.file_id,h.scope_id,entity_bucket(h.scope_id),to_timestamp(h.ts/1000.0),'matrix_media'
 FROM import_history_admitted h WHERE h.locator_id IS NOT NULL;

-- Only the surviving history graph can claim or publish an occurrence.
DELETE FROM import_uri_carriers c WHERE c.family IN ('matrix_body','matrix_html')
 AND NOT EXISTS(SELECT FROM import_history_admitted h WHERE h.id=c.id);
DELETE FROM import_uri_inputs c WHERE c.family IN ('matrix_body','matrix_html')
 AND NOT EXISTS(SELECT FROM import_history_admitted h WHERE h.id=c.id);
INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT DISTINCT c.source_id,c.owner,entity_bucket(c.owner),i.used_at,'matrix_content'
 FROM import_uri_carriers c JOIN import_uri_inputs i USING(family,owner,id)
 WHERE c.family IN ('matrix_body','matrix_html');
