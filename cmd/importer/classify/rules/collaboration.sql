-- rule: collaboration-owner-missing
-- class: orphaned
-- why: a collaboration is owned one-to-one by a space or a template content space (space.collaborationId, template_content_space.collaborationId); with neither admitted it has no owner
-- cite: S:domain/space/space/space.entity.ts:77; S:domain/template/template-content-space/template.content.space.entity.ts:53
SELECT c.id FROM collaboration c
WHERE NOT EXISTS (SELECT 1 FROM admitted.space s WHERE s."collaborationId" = c.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.template_content_space t WHERE t."collaborationId" = c.id)
