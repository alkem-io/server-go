-- rule: visual-owner-missing
-- class: orphaned
-- why: closure only: a visual belongs to a profile or to a media gallery (ManyToOne Profile and ManyToOne MediaGallery, both ON DELETE CASCADE; the table's FKs: these 2 owner columns + its own authorizationId; none into visual; exactly one of the two is set on every row); one with neither admitted has no owner
-- cite: S:domain/common/visual/visual.entity.ts:39-59
SELECT v.id FROM visual v
WHERE NOT EXISTS (SELECT 1 FROM admitted.profile p WHERE p.id = v."profileId")
  AND NOT EXISTS (SELECT 1 FROM admitted.media_gallery g WHERE g.id = v."mediaGalleryId")
