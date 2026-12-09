-- rule: device-push-token-user-missing
-- class: orphaned
-- why: closure only: a device push token belongs to one user (ManyToOne User, ON DELETE CASCADE, userId NOT NULL; the table's only FK); one whose user is not admitted has no owner (0 rows on the restore)
-- cite: S:domain/device-push-token/device.push.token.entity.ts:30-38
SELECT t.id FROM device_push_token t
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u.id = t."userId")
