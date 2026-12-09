-- rule: form-role-set-missing
-- class: orphaned
-- why: closure only: a form exists as the one-to-one applicationForm of a role set (role_set.applicationFormId, OneToOne JoinColumn; the restore's only FK into form); a form held by no admitted role set has no owner
-- cite: S:domain/access/role-set/role.set.entity.ts:35-41
SELECT f.id FROM form f
WHERE NOT EXISTS (SELECT 1 FROM admitted.role_set s WHERE s."applicationFormId" = f.id)
