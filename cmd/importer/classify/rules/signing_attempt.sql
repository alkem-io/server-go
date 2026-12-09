-- rule: signing-attempt-memo-missing
-- class: orphaned
-- why: closure only: a signing attempt belongs to one memo (memoId NOT NULL, FK ON DELETE CASCADE); one whose memo is not admitted has no parent. actorId is the signer (attribution); snapshotDocumentId/signedDocumentId are optional RESTRICT references to files
-- cite: S:domain/common/content-signing/signing.attempt.entity.ts:16-20; S:migrations/1788609600000-CreateSigningAttempt.ts:15; S:migrations/1788609600000-CreateSigningAttempt.ts:26
SELECT s.id FROM signing_attempt s
WHERE NOT EXISTS (SELECT 1 FROM admitted.memo m WHERE m.id = s."memoId")
