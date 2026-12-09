-- rule: user-account-missing
-- class: orphaned
-- why: a stored user requires its actual account endpoint; no account is synthesized
-- cite: S:domain/community/user/user.service.ts:240
SELECT u.id FROM "user" u WHERE NOT EXISTS(SELECT 1 FROM admitted.account a WHERE a.id=u."accountID")
