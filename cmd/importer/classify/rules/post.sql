-- rule: post-contribution-missing
-- class: orphaned
-- why: a post is owned one-to-one by its contribution (callout_contribution.postId); a post no admitted contribution holds has no owner (D1 counts 0; closure rule along the required owner)
-- cite: S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:55
SELECT p.id FROM post p
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_contribution c WHERE c."postId" = p.id)
