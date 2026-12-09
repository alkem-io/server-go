-- rule: templates_set-owner-missing
-- class: orphaned
-- why: a templates set is owned one-to-one by a templates manager or an innovation pack (templates_manager.templatesSetId, innovation_pack.templatesSetId); with neither admitted it has no owner
-- cite: S:domain/template/templates-manager/templates.manager.entity.ts:18; S:library/innovation-pack/innovation.pack.entity.ts:42
SELECT s.id FROM templates_set s
WHERE NOT EXISTS (SELECT 1 FROM admitted.templates_manager m WHERE m."templatesSetId" = s.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.innovation_pack p WHERE p."templatesSetId" = s.id)
