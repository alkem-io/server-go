-- rule: license-unowned
-- class: orphaned
-- why: a licence exists only as the one-to-one `license` of an account, space, collaboration or role set (each holds "licenseId"; the restore's 4 owner FKs into license, all used; license_entitlement holds the 5th FK as the licence's child); a licence held by no admitted owner has none. Its entitlements follow it and are not classified separately
-- cite: S:domain/space/account/account.entity.ts:44; S:domain/space/space/space.entity.ts:136; S:domain/collaboration/collaboration/collaboration.entity.ts:42; S:domain/access/role-set/role.set.entity.ts:27
SELECT l.id FROM license l
WHERE NOT EXISTS (SELECT 1 FROM admitted.account x WHERE x."licenseId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.space x WHERE x."licenseId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.collaboration x WHERE x."licenseId" = l.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.role_set x WHERE x."licenseId" = l.id)

-- rule: license-non-enum-type
-- class: bug-heritage
-- why: `type` is typed LicenseType (account, space, whiteboard, roleset, collaboration, template_content_space); the stored spelling `role-set` is a non-enum value (legacy writes LicenseType.ROLESET = `roleset`)
-- cite: S:common/enums/license.type.ts:3-10; S:domain/access/role-set/role.set.service.ts:190
SELECT l.id FROM license l
WHERE l.type NOT IN ('account', 'space', 'whiteboard', 'roleset', 'collaboration', 'template_content_space')
