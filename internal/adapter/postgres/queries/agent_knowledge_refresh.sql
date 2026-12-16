-- name: ReadAgentKnowledgeRefresh :one
SELECT p.knowledge_ingested_at AS last_completed_at,
 EXISTS (
  SELECT 1 FROM ai_invocation i
  WHERE i.target_id=a.id AND i.agent_id=a.id AND i.operation='ingest'
   AND i.status IN ('pending','running')
 ) AS in_progress
FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id
WHERE a.id=$1 AND a.entity_type='virtual_contributor' AND a.kind::text='vc';
