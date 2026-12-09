-- rule: user-settings-no-user
-- class: orphaned
-- why: settings are created by and for one user, which holds them one-to-one in "settingsId"; settings referenced by no admitted user have no owner
-- cite: S:domain/community/user/user.service.ts:201; S:domain/community/user/user.entity.ts:68-74
SELECT s.id FROM user_settings s
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u."settingsId" = s.id)
