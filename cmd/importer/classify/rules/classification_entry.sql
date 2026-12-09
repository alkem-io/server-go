-- rule: classification-entry-about-missing
-- class: orphaned
-- why: closure only: a classification entry belongs to one space About (ManyToOne SpaceAbout, ON DELETE CASCADE; the table's only FK); one whose About is NULL or not admitted has no parent
-- cite: S:domain/space/classification.entry/classification.entry.entity.ts:52-62
SELECT e.id FROM classification_entry e
WHERE NOT EXISTS (SELECT 1 FROM admitted.space_about a WHERE a.id = e."spaceAboutId")
