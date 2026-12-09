-- rule: account-unhosted
-- class: orphaned
-- why: an account is created only as the hosting account of a user or an organization (the two createAccount callers), which hold its id in "accountID"; an account referenced by no admitted user or organization has no owner (VCs, packs, hubs and L0 spaces are hosted BY an account, not its owner)
-- cite: S:domain/community/user/user.service.ts:240; S:domain/community/organization/organization.service.ts:166
SELECT a.id FROM account a
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u."accountID" = a.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.organization o WHERE o."accountID" = a.id)
