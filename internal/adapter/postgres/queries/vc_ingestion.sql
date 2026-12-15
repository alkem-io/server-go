-- name: LockVCIngestionAgent :one
SELECT id FROM agent WHERE id=$1 AND entity_type='virtual_contributor' FOR UPDATE;

-- name: CreateVCIngestion :exec
INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,proposal)
SELECT sqlc.arg(id)::uuid,a.id,sqlc.arg(actor)::uuid,'ingest',a.id,e.parent_id,sqlc.arg(proposal)::jsonb
FROM agent a JOIN entity e ON e.id=a.id WHERE a.id=sqlc.arg(agent)::uuid AND a.entity_type='virtual_contributor';

-- name: SupersedeVCIngestions :exec
UPDATE ai_invocation SET status='failed',finished_at=now(),error='superseded'
WHERE target_id=$1 AND operation='ingest' AND status IN ('pending','running');

-- name: ReadVCIngestion :one
SELECT i.proposal,i.on_behalf_of,i.status,p.id AS persona,p.engine,a.kind::text AS kind,a.knowledge_entity_id,
 COALESCE(e.entity_type::text,'')::text AS source_type,
 COALESCE(e.parent_id,'00000000-0000-0000-0000-000000000000')::uuid AS source_parent
FROM ai_invocation i JOIN agent a ON a.id=i.agent_id AND a.entity_type='virtual_contributor'
JOIN ai_persona p ON p.id=a.ai_persona_id
LEFT JOIN entity e ON e.id=a.knowledge_entity_id
WHERE i.id=sqlc.arg(id)::uuid AND i.agent_id=sqlc.arg(agent)::uuid AND i.operation='ingest';

-- name: StartVCIngestion :execrows
UPDATE ai_invocation SET status='running'
WHERE id=$1 AND operation='ingest' AND status IN ('pending','running');

-- name: FinishVCIngestion :exec
UPDATE ai_invocation SET status=sqlc.arg(status)::text,finished_at=now()
WHERE id=sqlc.arg(id)::uuid AND operation='ingest' AND status IN ('pending','running');

-- name: MarkVCKnowledgeIngested :exec
WITH marked AS (
 UPDATE ai_persona p SET knowledge_ingested_at=now() WHERE p.id=$1 RETURNING p.id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM marked);

-- name: ReadKnowledgeAudienceVersion :one
-- A short-lived opaque marker, never an access verdict or persisted job input.
SELECT xmin::text AS version FROM entity_fact
WHERE entity_id=$1 AND fact_id='parent_rights_policy';

-- name: LockKnowledgeAudienceVersion :one
SELECT xmin::text AS version FROM entity_fact
WHERE entity_id=$1 AND fact_id='parent_rights_policy' FOR SHARE;
