-- rule: lifecycle-unowned
-- class: orphaned
-- why: a lifecycle exists only as the one-to-one state machine of an application, invitation or organization verification (each holds "lifecycleId"; the restore's 3 FKs into lifecycle, all used); one held by no admitted owner has none
-- cite: S:domain/access/application/application.entity.ts:18-24; S:domain/access/invitation/invitation.entity.ts:19-25; S:domain/community/organization-verification/organization.verification.entity.ts:22-28
SELECT l.id FROM lifecycle l
WHERE NOT EXISTS (SELECT 1 FROM admitted.application x WHERE x."lifecycleId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.invitation x WHERE x."lifecycleId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.organization_verification x WHERE x."lifecycleId" = l.id)
