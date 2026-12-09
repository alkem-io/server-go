-- rule: messaging-platform-missing
-- class: orphaned
-- why: closure only: messaging exists as the one-to-one messaging of the platform (platform.messagingId, OneToOne JoinColumn on Platform); the restore's 2 FKs into messaging = this owner column + conversation.messagingId (its children); a messaging held by no admitted platform has no owner
-- cite: S:platform/platform/platform.entity.ts:70-76; S:domain/communication/messaging/messaging.entity.ts:8-16
SELECT m.id FROM messaging m
WHERE NOT EXISTS (SELECT 1 FROM admitted.platform p WHERE p."messagingId" = m.id)
