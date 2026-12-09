-- rule: platform-invitation-no-role-set
-- class: orphaned
-- why: closure only (D1 counts 0 orphaned): a platform invitation belongs to one role set (ManyToOne ON DELETE CASCADE); one whose role set is not admitted is a dependent of a skipped endpoint
-- cite: S:domain/access/invitation.platform/platform.invitation.entity.ts:16-25
SELECT i.id FROM platform_invitation i
WHERE NOT EXISTS (SELECT 1 FROM admitted.role_set r WHERE r.id = i."roleSetId")

-- rule: platform-invitation-non-enum-extra-role
-- class: bug-heritage
-- why: roleSetExtraRoles is typed RoleName[]; an element outside the RoleName enum (the retired names `vc-campaign`, `beta-tester`) is a non-enum value and names no role of any role set
-- cite: S:common/enums/role.name.ts:3-43; S:domain/access/invitation.platform/platform.invitation.entity.ts:30-31
SELECT i.id FROM admitted.platform_invitation i
WHERE EXISTS (
  SELECT 1 FROM unnest(string_to_array(i."roleSetExtraRoles", ',')) AS e(name)
  WHERE e.name <> '' AND e.name NOT IN (
    'member', 'lead', 'admin', 'associate', 'owner', 'platform-operations-admin', 'platform-roles-admin',
    'platform-content-full-access', 'platform-resource-admin', 'platform-settings-admin', 'platform-users-admin',
    'platform-support', 'platform-license-manager', 'platform-spaces-reader', 'platform-audit-reader',
    'feature-beta-tester', 'feature-virtual-assistant', 'feature-organization-creator', 'feature-vc-campaign',
    'registered', 'guest', 'anonymous'))
