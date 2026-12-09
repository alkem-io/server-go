-- rule: conversation-messaging-missing
-- class: orphaned
-- why: a conversation belongs to the platform messaging (ManyToOne messaging); a conversation with no admitted messaging has no parent
-- cite: S:domain/communication/conversation/conversation.entity.ts:33
SELECT cv.id FROM conversation cv
WHERE NOT EXISTS (SELECT 1 FROM admitted.messaging m WHERE m.id = cv."messagingId")

-- rule: conversation-direct-pair-surplus
-- class: bug-heritage
-- why: legacy creates a DIRECT conversation only after looking up an existing conversation_direct between the same two actors (advisory-locked dedup); every later direct of the same pair is one that lookup refuses
-- cite: S:domain/communication/conversation/conversation.service.ts:897; S:domain/communication/messaging/messaging.service.ts:196
SELECT d.id FROM (
  SELECT p.id, row_number() OVER (PARTITION BY p.a1, p.a2 ORDER BY p."createdDate", p.id) AS rn
  FROM (SELECT cv.id, cv."createdDate", min(m."actorId"::text) AS a1, max(m."actorId"::text) AS a2
        FROM admitted.conversation cv
        JOIN admitted.room r ON r.id = cv."roomId" AND r.type = 'conversation_direct'
        JOIN admitted.conversation_membership m ON m."conversationId" = cv.id
        GROUP BY cv.id, cv."createdDate"
        HAVING count(DISTINCT m."actorId") = 2) p) d
WHERE d.rn > 1
