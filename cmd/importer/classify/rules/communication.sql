-- rule: communication-community-missing
-- class: orphaned
-- why: a communication is owned one-to-one by its community (community.communicationId); a communication no admitted community holds has no owner
-- cite: S:domain/community/community/community.entity.ts:21
SELECT m.id FROM communication m
WHERE NOT EXISTS (SELECT 1 FROM admitted.community c WHERE c."communicationId" = m.id)
