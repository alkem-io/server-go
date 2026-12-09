-- rule: innovation_flow-collaboration-missing
-- class: orphaned
-- why: a flow is owned one-to-one by its collaboration (collaboration.innovationFlowId); a flow no admitted collaboration holds has no owner
-- cite: S:domain/collaboration/collaboration/collaboration.entity.ts:40
SELECT f.id FROM innovation_flow f
WHERE NOT EXISTS (SELECT 1 FROM admitted.collaboration c WHERE c."innovationFlowId" = f.id)
