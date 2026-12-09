-- rule: calendar_event-owner-missing
-- class: orphaned
-- why: an event belongs to a calendar, held by a timeline, held by a collaboration (ManyToOne calendar, OneToOne timeline.calendar, collaboration.timeline); an event whose chain reaches no admitted collaboration has no owner
-- cite: S:domain/timeline/event/event.entity.ts:41; S:domain/timeline/timeline/timeline.entity.ts:14; S:domain/collaboration/collaboration/collaboration.entity.ts:32
SELECT e.id FROM calendar_event e
WHERE NOT EXISTS (SELECT 1 FROM admitted.calendar ca
    JOIN admitted.timeline t ON t."calendarId" = ca.id
    JOIN admitted.collaboration co ON co."timelineId" = t.id
  WHERE ca.id = e."calendarId")
