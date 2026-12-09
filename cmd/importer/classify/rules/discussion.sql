-- rule: discussion-forum-missing
-- class: orphaned
-- why: a discussion belongs to the platform forum (ManyToOne forum); a discussion with no admitted forum has no parent (D1 counts 0; closure rule along the required owner)
-- cite: S:platform/forum-discussion/discussion.entity.ts:33
SELECT d.id FROM discussion d
WHERE NOT EXISTS (SELECT 1 FROM admitted.forum f WHERE f.id = d."forumId")
