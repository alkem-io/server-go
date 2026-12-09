-- rule: push-subscription-user-missing
-- class: orphaned
-- why: closure only: a push subscription belongs to one user (ManyToOne User, ON DELETE CASCADE, userId NOT NULL; the table's only FK); one whose user is not admitted has no owner
-- cite: S:domain/push-subscription/push.subscription.entity.ts:31-36
SELECT s.id FROM push_subscription s
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u.id = s."userId")
