-- rule: space_about-owner-missing
-- class: orphaned
-- why: an About is owned one-to-one by a space or a template content space (space.aboutId, template_content_space.aboutId); with neither admitted it has no owner
-- cite: S:domain/space/space/space.entity.ts:85; S:domain/template/template-content-space/template.content.space.entity.ts:61
SELECT a.id FROM space_about a
WHERE NOT EXISTS (SELECT 1 FROM admitted.space s WHERE s."aboutId" = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.template_content_space t WHERE t."aboutId" = a.id)
