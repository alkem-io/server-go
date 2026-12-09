-- rule: role-no-role-set
-- class: orphaned
-- why: a role definition belongs to one role set (ManyToOne roleSet, ON DELETE CASCADE); a role whose role set is not admitted is a dependent of a skipped owner (D1's 51 = 3 roles x 17 unreferenced role sets)
-- cite: S:domain/access/role/role.entity.ts:12-21
SELECT r.id FROM role r
WHERE NOT EXISTS (SELECT 1 FROM admitted.role_set s WHERE s.id = r."roleSetId")
