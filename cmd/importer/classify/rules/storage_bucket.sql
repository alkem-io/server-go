-- rule: storage-bucket-unowned
-- class: orphaned
-- why: a bucket exists only as the one-to-one bucket of a profile, the direct storage of an aggregator or the bucket of a media gallery (the restore's 4 FKs into storage_bucket = these 3 owner columns + file.storageBucketId, the bucket's children; storage_bucket.storageAggregatorId is the optional parent, NULL on 4,069 owned buckets), or the platform Matrix staging bucket the legacy config names by id; any other bucket held by no admitted owner has none
-- cite: S:domain/common/profile/profile.entity.ts:63-69; S:domain/storage/storage-aggregator/storage.aggregator.entity.ts:21-31; S:domain/common/media-gallery/media.gallery.entity.ts:22-28; S:migrations/1782300000001-MatrixMediaStorageBucket.ts:14-23; S:domain/communication/message-attachment/message.attachment.service.ts:59-62; SAT:server:alkemio.yml:421
SELECT b.id FROM storage_bucket b
WHERE b.id <> '00000000-0000-4000-8000-000000000013'
  AND NOT EXISTS (SELECT 1 FROM admitted.profile x WHERE x."storageBucketId" = b.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.storage_aggregator x WHERE x."directStorageId" = b.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.media_gallery x WHERE x."storageBucketId" = b.id)
