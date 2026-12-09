-- rule: reference-profile-missing
-- class: orphaned
-- why: closure only: a reference belongs to one profile (ManyToOne Profile, ON DELETE CASCADE; the restore's FKs: profileId = the owner, authorizationId = its own policy; none into reference); one whose profile is NULL or not admitted has no parent
-- cite: S:domain/common/reference/reference.entity.ts:18-27
SELECT r.id FROM reference r
WHERE NOT EXISTS (SELECT 1 FROM admitted.profile p WHERE p.id = r."profileId")
