-- rule: callouts_set-owner-missing
-- class: orphaned
-- why: a callouts set is owned one-to-one by a collaboration or a knowledge base (collaboration.calloutsSetId, knowledge_base.calloutsSetId); with neither admitted it has no owner
-- cite: S:domain/collaboration/collaboration/collaboration.entity.ts:21; S:domain/common/knowledge-base/knowledge.base.entity.ts:27
SELECT cs.id FROM callouts_set cs
WHERE NOT EXISTS (SELECT 1 FROM admitted.collaboration co WHERE co."calloutsSetId" = cs.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.knowledge_base k WHERE k."calloutsSetId" = cs.id)
