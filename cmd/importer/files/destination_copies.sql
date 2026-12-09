-- Retain a pointer-only target through its legacy bucket owner.
WITH retained AS (
 INSERT INTO import_file_uses(source_id,owner_id,bucket_id,used_at,carrier_kind)
 SELECT p.source_id,e.id,entity_bucket(e.id),min(p.used_at),'pointer_target'
 FROM import_file_uses p JOIN import_legacy_files f USING(source_id) JOIN entity e ON e.id=f.bucket_owner
 GROUP BY p.source_id,e.id HAVING NOT bool_or(p.owns_file AND p.bucket_id IS NOT NULL)
 RETURNING source_id,owner_id,bucket_id,used_at
), uses AS (
 SELECT DISTINCT ON (source_id,owner_id) source_id,owner_id,bucket_id,used_at
 FROM (
  SELECT source_id,owner_id,bucket_id,used_at FROM import_file_uses WHERE owns_file AND bucket_id IS NOT NULL
  UNION ALL SELECT * FROM retained WHERE bucket_id IS NOT NULL
 ) candidates
 ORDER BY source_id,owner_id,used_at NULLS LAST,bucket_id
)
SELECT source_id,owner_id,bucket_id,CASE WHEN row_number() OVER (
 PARTITION BY source_id ORDER BY (owner_id=bucket_owner) DESC NULLS LAST,used_at NULLS LAST,owner_id
)=1 THEN source_id ELSE uuidv7() END file_id
FROM uses LEFT JOIN import_legacy_files f USING(source_id);
