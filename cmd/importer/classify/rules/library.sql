-- rule: library-platform-missing
-- class: orphaned
-- why: closure only: the library exists as the one-to-one library of the platform (platform.libraryId, OneToOne JoinColumn on Platform; the restore's only FK into library); a library held by no admitted platform has no owner
-- cite: S:platform/platform/platform.entity.ts:30-36; S:library/library/library.entity.ts:4-5
SELECT l.id FROM library l
WHERE NOT EXISTS (SELECT 1 FROM admitted.platform p WHERE p."libraryId" = l.id)
