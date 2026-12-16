-- name: ReadAgentPersona :one
SELECT p.id AS persona, a.kind::text AS kind, p.config, p.engine, a.knowledge_entity_id,
 COALESCE((SELECT c.options#>ARRAY['agent_kinds',a.kind::text,'config_read']
  FROM entity_type_config c WHERE c.entity_type='service_actor'),'null'::jsonb)::jsonb AS config_policy
FROM agent a
JOIN LATERAL (SELECT p.id,p.config,p.engine FROM ai_persona p WHERE p.id=a.ai_persona_id OFFSET 0) p ON true
WHERE a.id=$1 AND a.entity_type='virtual_contributor';

-- name: ReadAgentProfile :one
-- Reads only the keyed VC and its persona, with the caller's requested, admitted fields.
SELECT COALESCE(engine.name,'')::text AS engine_name,
 (engine.capabilities->'display_name')::jsonb AS display_name,
 COALESCE(engine.enabled,false)::boolean AS enabled, engine.capabilities,
 NULLIF(engine.capabilities->'model_card','null'::jsonb)::jsonb AS engine_card,
 CASE WHEN sqlc.arg(want_description)::boolean THEN (SELECT av.value
  FROM entity_attribute av WHERE av.entity_id=a.id AND av.attribute_type_id=(
   SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='knowledge_description')) END::jsonb AS description,
 CASE WHEN sqlc.arg(want_card)::boolean THEN (SELECT c.options#>ARRAY['agent_kinds',a.kind::text,'model_card']
  FROM entity_type_config c WHERE c.entity_type='service_actor') END::jsonb AS card,
 COALESCE(attestation.id,'00000000-0000-0000-0000-000000000000')::uuid AS attestation,
 COALESCE(attestation.format::text,'')::text AS attestation_format,
 COALESCE(attestation.status::text,'')::text AS attestation_status, attestation.claims
FROM agent a
LEFT JOIN LATERAL (
 SELECT e.name,e.enabled,e.capabilities FROM ai_persona p
 JOIN LATERAL (SELECT e.name,e.enabled,e.capabilities FROM ai_engine e WHERE e.name=p.engine OFFSET 0) e ON true
 WHERE p.id=a.ai_persona_id AND sqlc.arg(want_engine)::boolean OFFSET 0
) engine ON true
LEFT JOIN LATERAL (
 SELECT att.id,att.format,att.status,att.claims FROM attestation att
 WHERE sqlc.arg(want_card)::boolean AND att.subject_entity_id=a.id AND att.kind_id=(
  SELECT t.id FROM attribute_type t WHERE t.namespace='trust' AND t.name='agent_model_card')
 ORDER BY att.issued_at DESC,att.id DESC LIMIT 1
) attestation ON true
WHERE a.id=sqlc.arg(id)::uuid AND a.entity_type='virtual_contributor';

-- name: ReadAgentSecretPaths :many
SELECT input_path,reference_path FROM agent_config_secret_path WHERE kind::text=$1::text ORDER BY input_path;

-- name: StorePersonaSecret :execrows
INSERT INTO secret(id,owner_entity_id,kind,ciphertext)
VALUES(sqlc.arg(id),sqlc.arg(persona),sqlc.arg(kind),sqlc.arg(ciphertext))
ON CONFLICT(id) DO UPDATE SET ciphertext=excluded.ciphertext,rotated_at=now()
WHERE secret.owner_entity_id=excluded.owner_entity_id AND secret.kind=excluded.kind;

-- name: ReadAgentEngineEnabled :one
SELECT enabled FROM ai_engine WHERE name=$1;

-- name: UpdateContributor :execrows
WITH changed AS (
 UPDATE agent SET knowledge_entity_id=COALESCE(sqlc.narg(knowledge)::uuid,knowledge_entity_id),
  knowledge_kind=CASE WHEN sqlc.narg(knowledge)::uuid IS NULL THEN knowledge_kind ELSE 'space' END,
  listed=COALESCE(sqlc.narg(listed)::boolean,listed),
  discovery_scope=COALESCE(sqlc.narg(discovery)::public.discovery_scope,discovery_scope)
 WHERE id=sqlc.arg(id)::uuid AND entity_type='virtual_contributor' RETURNING id,ai_persona_id,knowledge_entity_id
), persona AS (
 UPDATE ai_persona p SET config=sqlc.narg(config)::jsonb
 FROM changed WHERE p.id=changed.ai_persona_id AND sqlc.narg(config)::jsonb IS NOT NULL RETURNING p.id
), visibility AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT kb.id,kb.entity_type,'contents_visible',ROW('boolean',sqlc.narg(knowledge_contents_visible)::boolean,NULL,NULL)::public.authz_scalar
 FROM changed a JOIN entity kb ON kb.id=a.knowledge_entity_id AND kb.parent_id=a.id AND kb.entity_type='knowledge_base'
 WHERE sqlc.narg(knowledge_contents_visible)::boolean IS NOT NULL
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value RETURNING entity_id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed UNION ALL SELECT id FROM persona UNION ALL SELECT entity_id FROM visibility)
 AND (sqlc.narg(knowledge_contents_visible)::boolean IS NULL OR EXISTS(SELECT FROM visibility));
