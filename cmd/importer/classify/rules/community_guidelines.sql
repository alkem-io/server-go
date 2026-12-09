-- rule: community_guidelines-owner-missing
-- class: orphaned
-- why: guidelines are owned one-to-one by a space About or a guidelines template (space_about.guidelinesId, template.communityGuidelinesId); with neither admitted they have no owner
-- cite: S:domain/space/space.about/space.about.entity.ts:30; S:domain/template/template/template.entity.ts:63
SELECT g.id FROM community_guidelines g
WHERE NOT EXISTS (SELECT 1 FROM admitted.space_about a WHERE a."guidelinesId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.template t WHERE t."communityGuidelinesId" = g.id)
