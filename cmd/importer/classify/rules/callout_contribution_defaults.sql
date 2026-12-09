-- rule: callout-contribution-defaults-callout-missing
-- class: orphaned
-- why: closure only: contribution defaults exist as the one-to-one contributionDefaults of a callout (callout.contributionDefaultsId, OneToOne JoinColumn; the restore's only FK into callout_contribution_defaults); defaults held by no admitted callout have no owner
-- cite: S:domain/collaboration/callout/callout.entity.ts:54-60
SELECT d.id FROM callout_contribution_defaults d
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout c WHERE c."contributionDefaultsId" = d.id)
