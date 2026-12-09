-- rule: collabora_document-owner-missing
-- class: orphaned
-- why: a collabora document is owned one-to-one by a framing or a contribution (callout_framing.collaboraDocumentId, callout_contribution.collaboraDocumentId); with neither admitted it has no owner
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:96; S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:71
SELECT d.id FROM collabora_document d
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."collaboraDocumentId" = d.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution c WHERE c."collaboraDocumentId" = d.id)

-- rule: collabora_document-no-file
-- class: bug-heritage
-- why: every legacy create path backs a collabora document with its file (upload, copy or blank create); a row with documentId NULL has no file (D1 counts it as bug heritage)
-- cite: S:domain/collaboration/collabora-document/collabora.document.service.ts:212
SELECT d.id FROM collabora_document d WHERE d."documentId" IS NULL
