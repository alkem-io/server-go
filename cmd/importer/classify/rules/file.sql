-- rule: file-no-bucket
-- class: orphaned
-- why: a file (Document) lives in one storage bucket (ManyToOne storageBucket, ON DELETE CASCADE); a NULL "storageBucketId" or a bucket that is not admitted is a dangling functional reference
-- cite: S:domain/storage/document/document.entity.ts:57-66
SELECT f.id FROM file f
WHERE f."storageBucketId" IS NULL
   OR NOT EXISTS (SELECT 1 FROM admitted.storage_bucket b WHERE b.id = f."storageBucketId")

-- rule: file-outside-bucket-limits
-- class: bug-heritage
-- why: every user-facing (policy-bearing) file enters its bucket through upload or copy, which refuse a size above the bucket maxFileSize and a MIME type not in the bucket allowedMimeTypes; file-service treats maxFileSize 0 / an empty list as unrestricted (the Matrix staging bucket); policy-less internal rows are not uploads
-- cite: S:domain/storage/storage-bucket/storage.bucket.service.ts:809-830; S:domain/storage/storage-bucket/storage.bucket.service.ts:379-384; S:domain/storage/storage-bucket/storage.bucket.service.ts:440-441; SAT:file-service:internal/domain/service/ingest.go:294; SAT:file-service:internal/domain/service/ingest.go:301-306
SELECT f.id FROM admitted.file f JOIN admitted.storage_bucket b ON b.id = f."storageBucketId"
WHERE f."authorizationId" IS NOT NULL
  AND ((b."maxFileSize" > 0 AND f.size > b."maxFileSize")
    OR (b."allowedMimeTypes" <> '' AND NOT (f."mimeType" = ANY (string_to_array(b."allowedMimeTypes", ',')))))
