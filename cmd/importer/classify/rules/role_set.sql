-- rule: role-set-unowned
-- class: orphaned
-- why: a role set exists only as the one-to-one `roleSet` of a community, an organization or the platform (each holds "roleSetId"; the restore's 8 FKs into role_set = these 3 owner columns + 4 children holding their role set (role, application, invitation, platform_invitation) + the parentRoleSetId pointer); a role set held by no admitted owner has none
-- cite: S:domain/community/community/community.entity.ts:33; S:domain/community/organization/organization.entity.ts:79; S:platform/platform/platform.entity.ts:62
SELECT s.id FROM role_set s
WHERE NOT EXISTS (SELECT 1 FROM admitted.community x WHERE x."roleSetId" = s.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.organization x WHERE x."roleSetId" = s.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.platform x WHERE x."roleSetId" = s.id)
