-- rule: actor-cti-child-missing
-- class: orphaned
-- why: an actor row is the CTI base row of exactly one child entity (TableInheritance CTI on `type`; user, organization, virtual contributor, virtual assistant, account and space are its ChildEntity tables, each sharing the actor id); an actor whose child is not admitted (an unhosted account, a VC whose account or body of knowledge is gone) is the base half of a skipped entity. Owner columns: the restore has 11 FKs into actor = the 6 CTI child id columns (account, organization, space, user, virtual_assistant, virtual_contributor .id, all used here) + 5 children/references that are not owners (conversation_membership.actorId, credential.actorId, in_app_notification.contributorActorId, invitation.createdBy, invitation.invitedActorId)
-- cite: S:domain/actor/actor/actor.entity.ts:7-11; S:domain/community/user/user.entity.ts:18; S:domain/community/organization/organization.entity.ts:20; S:domain/community/virtual-contributor/virtual.contributor.entity.ts:24; S:domain/community/virtual-assistant/virtual.assistant.entity.ts:16-20; S:domain/space/account/account.entity.ts:15; S:domain/space/space/space.entity.ts:26
SELECT a.id FROM actor a
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" x WHERE x.id = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.organization x WHERE x.id = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.virtual_contributor x WHERE x.id = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.virtual_assistant x WHERE x.id = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.account x WHERE x.id = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.space x WHERE x.id = a.id)
