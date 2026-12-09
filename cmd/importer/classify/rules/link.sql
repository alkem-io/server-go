-- rule: link-owner-missing
-- class: orphaned
-- why: closure only: a link exists as the one-to-one link of a callout framing or of a callout contribution (each holds "linkId", OneToOne JoinColumn); the restore's 2 FKs into link are exactly these owner columns, both used; a link held by no admitted owner has none
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:54-60; S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:57-63
SELECT l.id FROM link l
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."linkId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution c WHERE c."linkId" = l.id)
