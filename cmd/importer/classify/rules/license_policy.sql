-- rule: license-policy-framework-missing
-- class: orphaned
-- why: closure only: the licence policy exists as the one-to-one licensePolicy of the licensing framework (licensing_framework.licensePolicyId, OneToOne JoinColumn; the restore's only FK into license_policy); one held by no admitted framework has no owner
-- cite: S:platform/licensing/credential-based/licensing-framework/licensing.framework.entity.ts:22-28
SELECT p.id FROM license_policy p
WHERE NOT EXISTS (SELECT 1 FROM admitted.licensing_framework f WHERE f."licensePolicyId" = p.id)
