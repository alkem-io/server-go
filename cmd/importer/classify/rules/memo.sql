-- rule: memo-owner-missing
-- class: orphaned
-- why: a memo is owned one-to-one by a framing or a contribution (callout_framing.memoId, callout_contribution.memoId); with neither admitted it has no owner
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:68; S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:43
SELECT m.id FROM memo m
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."memoId" = m.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution c WHERE c."memoId" = m.id)
