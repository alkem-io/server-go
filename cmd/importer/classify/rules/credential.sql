-- rule: credential-no-holder
-- class: orphaned
-- why: a credential is held by one actor (ManyToOne actor, ON DELETE CASCADE): a NULL "actorId" or a holder that is no admitted actor (user, organization, virtual contributor, virtual assistant, account or space, read through the CTI child) leaves it without its required owner
-- cite: S:domain/actor/credential/credential.entity.ts:15-21
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space)
SELECT c.id FROM credential c
WHERE c."actorId" IS NULL OR NOT EXISTS (SELECT 1 FROM live_actor l WHERE l.id = c."actorId")

-- rule: credential-scope-gone
-- class: orphaned
-- why: a scoped credential (non-blank "resourceID") exists only while its scope does: removing a space's or organization's role set revokes every role credential on it (removeAllRoleAssignments), so one whose resourceID names no admitted actor-kind row or user group points at a deleted scope; D1 names the 3 associate + 2 admin rows on deleted organizations, the same rule covers every scope kind
-- cite: S:domain/access/role-set/role.set.service.ts:246
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space)
SELECT c.id FROM credential c
WHERE c."resourceID" <> ''
  AND NOT EXISTS (SELECT 1 FROM live_actor l WHERE l.id::text = c."resourceID")
  AND NOT EXISTS (SELECT 1 FROM admitted.user_group g WHERE g.id::text = c."resourceID")
