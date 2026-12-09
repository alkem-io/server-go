-- rule: invitation-endpoint-gone
-- class: orphaned
-- why: closure only (D1 counts 0 orphaned): an invitation belongs to one role set and names one invited actor (both ManyToOne ON DELETE CASCADE); one whose role set is not admitted or whose invitee is no admitted actor (read through the CTI child) is a dependent of a skipped endpoint
-- cite: S:domain/access/invitation/invitation.entity.ts:30-32; S:domain/access/invitation/invitation.entity.ts:52-61
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space)
SELECT i.id FROM invitation i
WHERE NOT EXISTS (SELECT 1 FROM admitted.role_set r WHERE r.id = i."roleSetId")
   OR NOT EXISTS (SELECT 1 FROM live_actor l WHERE l.id = i."invitedActorId")

-- rule: invitation-to-parent-without-parent
-- class: bug-heritage
-- why: invitedToParent is set only when the role set has a parent, and accepting refuses an invitation flagged invitedToParent whose role set has no parent role set
-- cite: S:domain/access/role-set/role.set.service.ts:919-923; S:domain/access/role-set/role.set.resolver.mutations.membership.ts:1830-1846
SELECT i.id FROM admitted.invitation i JOIN admitted.role_set r ON r.id = i."roleSetId"
WHERE i."invitedToParent" AND r."parentRoleSetId" IS NULL
