-- rule: activity-collaboration-missing
-- class: orphaned
-- why: an activity is logged against its collaboration (collaborationID NOT NULL, no FK); a row whose collaboration is not admitted has no parent
-- cite: S:platform/activity/activity.entity.ts:29
SELECT a.id FROM activity a
WHERE NOT EXISTS (SELECT 1 FROM admitted.collaboration c WHERE c.id = a."collaborationID")
