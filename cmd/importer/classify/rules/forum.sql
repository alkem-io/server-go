-- rule: forum-platform-missing
-- class: orphaned
-- why: closure only: the forum exists as the one-to-one forum of the platform (platform.forumId, OneToOne JoinColumn on Platform); the restore's 2 FKs into forum = this owner column + discussion.forumId (its children); a forum held by no admitted platform has no owner
-- cite: S:platform/platform/platform.entity.ts:22-28
SELECT f.id FROM forum f
WHERE NOT EXISTS (SELECT 1 FROM admitted.platform p WHERE p."forumId" = f.id)
