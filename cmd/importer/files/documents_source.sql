-- FIL03: document bodies, editing facts, preview settings, and signed-only attestations.
WITH bodies AS (
 SELECT w.id,w."contentPointer" locator,w."contentVersion" version,w."contentUpdatePolicy" policy,
  w."previewSettings" preview,w."draftExpiresAt" draft,false is_memo
 FROM admitted.whiteboard w
 UNION ALL SELECT m.id,m."contentPointer",m."contentVersion",m."contentUpdatePolicy",NULL,NULL,true FROM admitted.memo m
 UNION ALL SELECT c.id,c."documentId"::text,1,NULL,NULL,NULL,false FROM admitted.collabora_document c
), signed AS (
 SELECT s.id,s."memoId" document_id,s."actorId" actor_id,s."createdDate" created_at,s."updatedDate" issued_at,s.status::text,
   s."contentSha256" digest,s."signedDocumentId" file_id,s."signerEvidence" evidence
 FROM admitted.signing_attempt s
)
SELECT jsonb_build_object('bodies',COALESCE((SELECT jsonb_agg(to_jsonb(d)) FROM bodies d),'[]'),
 'signing',COALESCE((SELECT jsonb_agg(to_jsonb(s)) FROM signed s),'[]'));
