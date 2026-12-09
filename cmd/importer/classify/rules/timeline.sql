-- rule: timeline-collaboration-missing
-- class: orphaned
-- why: closure only: a timeline exists as the one-to-one timeline of a collaboration (collaboration.timelineId, OneToOne JoinColumn; the restore's only FK into timeline); one held by no admitted collaboration has no owner
-- cite: S:domain/collaboration/collaboration/collaboration.entity.ts:26-32
SELECT t.id FROM timeline t
WHERE NOT EXISTS (SELECT 1 FROM admitted.collaboration c WHERE c."timelineId" = t.id)
