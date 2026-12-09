-- rule: templates_manager-owner-missing
-- class: orphaned
-- why: a templates manager is owned one-to-one by an L0 space or the platform (space.templatesManagerId, platform.templatesManagerId); with neither admitted it has no owner
-- cite: S:domain/space/space/space.entity.ts:134; S:platform/platform/platform.entity.ts:44
SELECT m.id FROM templates_manager m
WHERE NOT EXISTS (SELECT 1 FROM admitted.space s WHERE s."templatesManagerId" = m.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.platform p WHERE p."templatesManagerId" = m.id)
