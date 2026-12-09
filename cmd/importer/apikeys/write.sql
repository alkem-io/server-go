-- Scopes: legacy [{operations:[...]}] compacts to the distinct operations in first-seen order (002:75); a key
-- without operations or with an unsupported legacy operation is refused here.
CREATE TEMP TABLE import_api_keys ON COMMIT DROP AS
 SELECT k.id,k.user_id,k.name,k.description,k.key_hash,s.scopes,k.created_at,k.updated_at,k.expires_at,k.last_used_at,
 NULLIF(k.ip,'') ip,k.active,
 CASE WHEN k.actor_id IS NOT NULL THEN 'assistant_bootstrap_key' -- 002:80, minted by the assistant's own code
 WHEN e.id IS NULL THEN 'unloaded_principal'
 WHEN k.key_hash !~ '^[0-9a-fA-F]{64}$' THEN 'malformed_key_hash'
 WHEN cardinality(s.scopes)=0 THEN 'empty_scopes'
 WHEN EXISTS(SELECT FROM unnest(s.scopes) x(v) WHERE x.v NOT IN ('read','tools')) THEN 'undeclared_scope'
 WHEN NULLIF(k.ip,'') IS NOT NULL AND NOT pg_input_is_valid(k.ip,'inet') THEN 'invalid_last_used_ip' END refusal
 FROM jsonb_to_recordset($1::jsonb->'keys') k(id uuid,user_id uuid,actor_id uuid,name text,description text,key_hash text,
 scopes jsonb,created_at timestamptz,updated_at timestamptz,expires_at timestamptz,last_used_at timestamptz,ip text,active boolean)
 LEFT JOIN entity e ON e.id=k.user_id AND e.entity_type='user'
 CROSS JOIN LATERAL (SELECT COALESCE(array_agg(v ORDER BY first),'{}') scopes FROM (
  SELECT b.v,min(ARRAY[a.o,b.o]) first
  FROM jsonb_array_elements(CASE jsonb_typeof(k.scopes) WHEN 'array' THEN k.scopes ELSE '[]' END) WITH ORDINALITY a(scope,o)
  CROSS JOIN LATERAL jsonb_array_elements_text(CASE jsonb_typeof(a.scope->'operations') WHEN 'array' THEN a.scope->'operations' ELSE '[]' END)
  WITH ORDINALITY b(v,o) GROUP BY b.v) d) s;
-- 002:79: an inactive key is revoked at its updatedDate by the unrecorded revoker.
INSERT INTO api_key(id,actor_id,name,description,key_hash,scopes,created_at,expires_at,last_used_at,last_used_from_ip,revoked_at,revoked_by)
 SELECT k.id,k.user_id,k.name,k.description,decode(k.key_hash,'hex'),k.scopes,k.created_at,k.expires_at,k.last_used_at,k.ip::inet,
 CASE WHEN NOT k.active THEN k.updated_at END,CASE WHEN NOT k.active THEN m.entity_id END
 FROM import_api_keys k CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-revoker' AND k.refusal IS NULL;
