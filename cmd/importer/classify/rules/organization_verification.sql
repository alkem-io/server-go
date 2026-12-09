-- rule: organization-verification-no-organization
-- class: orphaned
-- why: a verification exists only as the one-to-one `verification` of its organization (the organization holds "verificationId"); one held by no admitted organization has no owner (the same 3 rows also carry an "organizationID" back-pointer matching no organization)
-- cite: S:domain/community/organization/organization.entity.ts:63-69
SELECT v.id FROM organization_verification v
WHERE NOT EXISTS (SELECT 1 FROM admitted.organization o WHERE o."verificationId" = v.id)
