-- rule: in-app-notification-cascade-endpoint-gone
-- class: orphaned
-- why: closure only (D1 counts 0 orphaned): all 11 entity references of a notification are FKs ON DELETE CASCADE (receiver and user to user, space, organization, application, invitation, callout, contribution, room, calendar event, contributor actor), so legacy deletes the notification with any of them; one referencing a row that is not admitted is a dependent of a skipped endpoint
-- cite: S:platform/in-app-notification/in.app.notification.entity.ts:71; S:platform/in-app-notification/in.app.notification.entity.ts:93-237
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space)
SELECT n.id FROM in_app_notification n
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" x WHERE x.id = n."receiverID")
   OR (n."userID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted."user" x WHERE x.id = n."userID"))
   OR (n."spaceID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.space x WHERE x.id = n."spaceID"))
   OR (n."organizationID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.organization x WHERE x.id = n."organizationID"))
   OR (n."applicationID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.application x WHERE x.id = n."applicationID"))
   OR (n."invitationID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.invitation x WHERE x.id = n."invitationID"))
   OR (n."calloutID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.callout x WHERE x.id = n."calloutID"))
   OR (n."contributionID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution x WHERE x.id = n."contributionID"))
   OR (n."roomID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.room x WHERE x.id = n."roomID"))
   OR (n."calendarEventID" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.calendar_event x WHERE x.id = n."calendarEventID"))
   OR (n."contributorActorId" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM live_actor l WHERE l.id = n."contributorActorId"))
