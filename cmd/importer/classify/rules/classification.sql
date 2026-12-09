-- rule: classification-owner-missing
-- class: orphaned
-- why: a classification is owned one-to-one by a callout or a contribution (callout.classificationId, callout_contribution.classificationId); with neither admitted it has no owner
-- cite: S:domain/collaboration/callout/callout.entity.ts:52; S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:81
SELECT c.id FROM classification c
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout x WHERE x."classificationId" = c.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution y WHERE y."classificationId" = c.id)
