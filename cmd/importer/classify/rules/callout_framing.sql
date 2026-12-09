-- rule: callout_framing-callout-missing
-- class: orphaned
-- why: a framing is owned one-to-one by its callout (callout.framingId); a framing no admitted callout holds has no owner
-- cite: S:domain/collaboration/callout/callout.entity.ts:41
SELECT f.id FROM callout_framing f
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout c WHERE c."framingId" = f.id)

-- rule: callout_framing-type-child-mismatch
-- class: bug-heritage
-- why: the framing type names the one child it carries (whiteboard, link, memo, media_gallery, poll, collabora_document, form); a row whose child set disagrees with its type is an inconsistent type/child pair
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:34
SELECT f.id FROM callout_framing f
WHERE (f."whiteboardId" IS NOT NULL) <> (f.type = 'whiteboard')
   OR (f."linkId" IS NOT NULL) <> (f.type = 'link')
   OR (f."memoId" IS NOT NULL) <> (f.type = 'memo')
   OR (f."mediaGalleryId" IS NOT NULL) <> (f.type = 'media_gallery')
   OR (f."pollId" IS NOT NULL) <> (f.type = 'poll')
   OR (f."collaboraDocumentId" IS NOT NULL) <> (f.type = 'collabora_document')
   OR EXISTS (SELECT 1 FROM callout_form cf WHERE cf."framingId" = f.id) <> (f.type = 'form')
