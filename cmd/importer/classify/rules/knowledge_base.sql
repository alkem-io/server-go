-- rule: knowledge-base-no-virtual-contributor
-- class: orphaned
-- why: a knowledge base is created by and for one virtual contributor, which holds it one-to-one in "knowledgeBaseId"; one referenced by no admitted virtual contributor has no owner
-- cite: S:domain/community/virtual-contributor/virtual.contributor.service.ts:129; S:domain/community/virtual-contributor/virtual.contributor.entity.ts:84-90
SELECT k.id FROM knowledge_base k
WHERE NOT EXISTS (SELECT 1 FROM admitted.virtual_contributor v WHERE v."knowledgeBaseId" = k.id)
