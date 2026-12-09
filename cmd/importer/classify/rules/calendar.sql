-- rule: calendar-timeline-missing
-- class: orphaned
-- why: closure only: a calendar exists as the one-to-one calendar of a timeline (timeline.calendarId, OneToOne JoinColumn); the restore's 2 FKs into calendar = this owner column + calendar_event.calendarId (its children); one held by no admitted timeline has no owner
-- cite: S:domain/timeline/timeline/timeline.entity.ts:8-14
SELECT ca.id FROM calendar ca
WHERE NOT EXISTS (SELECT 1 FROM admitted.timeline t WHERE t."calendarId" = ca.id)
