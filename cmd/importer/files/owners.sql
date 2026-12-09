-- Provision the declared bucket for imported owners.
INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
 SELECT e.id,c.default_allowed_mime,(c.options#>>'{storage,default_bucket,max_file_size}')::bigint
 FROM entity e JOIN entity_type_config c USING(entity_type)
 WHERE c.options#>'{storage,default_bucket}' IS NOT NULL
 ON CONFLICT(entity_id) DO NOTHING;
