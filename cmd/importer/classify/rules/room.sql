-- rule: room-owner-missing
-- class: orphaned
-- why: a room is owned one-to-one by a callout, post, calendar event, discussion (comments), communication (updates) or conversation; with none of them admitted it has no owner
-- cite: S:domain/collaboration/callout/callout.entity.ts:78; S:domain/collaboration/post/post.entity.ts:18; S:platform/forum-discussion/discussion.entity.ts:19; S:domain/communication/communication/communication.entity.ts:21; S:domain/communication/conversation/conversation.entity.ts:41
SELECT r.id FROM room r
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout x WHERE x."commentsId" = r.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.post x WHERE x."commentsId" = r.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.calendar_event x WHERE x."commentsId" = r.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.discussion x WHERE x."commentsId" = r.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.communication x WHERE x."updatesId" = r.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.conversation x WHERE x."roomId" = r.id)

-- rule: room-type-not-enum
-- class: bug-heritage
-- why: room.type is the legacy RoomType enum (post, calendar_event, discussion_forum, updates, callout, conversation, conversation_direct, conversation_group); any other value is a non-enum value
-- cite: S:common/enums/room.type.ts:3
SELECT r.id FROM room r
WHERE r.type NOT IN ('post', 'calendar_event', 'discussion_forum', 'updates', 'callout', 'conversation',
                     'conversation_direct', 'conversation_group')
