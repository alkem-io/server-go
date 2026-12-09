-- rule: community-space-missing
-- class: orphaned
-- why: a community is owned one-to-one by its space (space.communityId); a community no admitted space holds has no owner
-- cite: S:domain/space/space/space.entity.ts:93
SELECT c.id FROM community c
WHERE NOT EXISTS (SELECT 1 FROM admitted.space s WHERE s."communityId" = c.id)
