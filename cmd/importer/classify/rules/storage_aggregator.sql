-- rule: storage-aggregator-unowned
-- class: orphaned
-- why: an aggregator exists only as the one-to-one `storageAggregator` of an account, conversation, organization, platform, space or user (each holds "storageAggregatorId"; the restore's 8 FKs into storage_aggregator = these 6 owner columns + parentStorageAggregatorId (optional ManyToOne parent, SET NULL) + storage_bucket.storageAggregatorId (child)); one held by no admitted owner has none
-- cite: S:domain/space/account/account.entity.ts:52; S:domain/communication/conversation/conversation.entity.ts:62; S:domain/community/organization/organization.entity.ts:71; S:platform/platform/platform.entity.ts:46; S:domain/space/space/space.entity.ts:102; S:domain/community/user/user.entity.ts:76
SELECT g.id FROM storage_aggregator g
WHERE NOT EXISTS (SELECT 1 FROM admitted.account x WHERE x."storageAggregatorId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.conversation x WHERE x."storageAggregatorId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.organization x WHERE x."storageAggregatorId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.platform x WHERE x."storageAggregatorId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.space x WHERE x."storageAggregatorId" = g.id)
  AND NOT EXISTS (SELECT 1 FROM admitted."user" x WHERE x."storageAggregatorId" = g.id)

-- rule: storage-aggregator-non-enum-type
-- class: bug-heritage
-- why: every create path passes a StorageAggregatorType (createStorageAggregator(type, ...)), and resolving the parent entity switches on it and throws NotSupportedException for any other value; a NULL or non-enum `type` is refused
-- cite: S:common/enums/storage.aggregator.type.ts:3-10; S:domain/storage/storage-aggregator/storage.aggregator.service.ts:35-42; S:domain/storage/storage-aggregator/storage.aggregator.service.ts:290; S:domain/storage/storage-aggregator/storage.aggregator.service.ts:365-369
SELECT g.id FROM storage_aggregator g
WHERE g.type IS NULL OR g.type NOT IN ('space', 'account', 'user', 'organization', 'platform', 'conversation')
