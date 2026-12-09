-- rule: media_gallery-framing-missing
-- class: orphaned
-- why: a media gallery is owned one-to-one by a callout framing (callout_framing.mediaGalleryId); a gallery no admitted framing holds has no owner
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:76
SELECT g.id FROM media_gallery g
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."mediaGalleryId" = g.id)
