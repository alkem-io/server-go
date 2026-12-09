-- rule: template_content_space-owner-missing
-- class: orphaned
-- why: a content-space root is owned one-to-one by its space template (template.contentSpaceId), a nested one by its parent content space (ManyToOne parentSpace); with neither admitted it has no owner
-- cite: S:domain/template/template/template.entity.ts:87; S:domain/template/template-content-space/template.content.space.entity.ts:45
SELECT c.id FROM template_content_space c
WHERE NOT EXISTS (SELECT 1 FROM admitted.template t WHERE t."contentSpaceId" = c.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.template_content_space p WHERE p.id = c."parentSpaceId")
