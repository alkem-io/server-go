-- rule: conversation-membership-endpoint-missing
-- class: orphaned
-- why: closure only: a membership links one actor to one conversation (ManyToOne Conversation and ManyToOne Actor, both primary-key columns ON DELETE CASCADE); a membership whose conversation or member actor is not admitted (e.g. a VC skipped with its account) links a skipped endpoint
-- cite: S:domain/communication/conversation-membership/conversation.membership.entity.ts:15-35
SELECT m."conversationId", m."actorId" FROM conversation_membership m
WHERE NOT EXISTS (SELECT 1 FROM admitted.conversation c WHERE c.id = m."conversationId")
   OR NOT EXISTS (SELECT 1 FROM admitted.actor a WHERE a.id = m."actorId")
