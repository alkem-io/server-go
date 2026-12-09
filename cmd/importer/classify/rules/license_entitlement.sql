-- rule: license-entitlement-license-missing
-- class: orphaned
-- why: closure only: an entitlement belongs to one licence (ManyToOne License, ON DELETE CASCADE; the table's only FK); D1 leaves the entitlements of its 35 orphaned licences uncounted ("follow"), this counts them: one whose licence is NULL or not admitted has no parent
-- cite: S:domain/common/license-entitlement/license.entitlement.entity.ts:14-23
SELECT e.id FROM license_entitlement e
WHERE NOT EXISTS (SELECT 1 FROM admitted.license l WHERE l.id = e."licenseId")
