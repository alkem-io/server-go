-- rule: licensing-framework-platform-missing
-- class: orphaned
-- why: closure only: the licensing framework exists as the one-to-one licensingFramework of the platform (platform.licensingFrameworkId, OneToOne JoinColumn on Platform); the restore's 2 FKs into licensing_framework = this owner column + license_plan.licensingFrameworkId (its children); one held by no admitted platform has no owner
-- cite: S:platform/platform/platform.entity.ts:54-60
SELECT f.id FROM licensing_framework f
WHERE NOT EXISTS (SELECT 1 FROM admitted.platform p WHERE p."licensingFrameworkId" = f.id)
