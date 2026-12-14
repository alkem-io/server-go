package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"testing"
	"time"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

func TestImporterMappedFilesAndInlineDocumentVersion(t *testing.T) {
	f := newImportFixture(t, "File owner")
	ctx := t.Context()
	user := f.users[0].ID
	bucket := f.fileBucket(t, user)
	spaceAggregator, accountAggregator := uuid.New(), uuid.New()
	boardProfile, boardBucket, bodyFile, asset, startingAsset := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	body, snapshot, image := []byte("original physical bytes"), []byte("old snapshot"), []byte("image bytes")
	scene := ycrdt.NewDoc("fixture-import")
	defer scene.Destroy()
	scene.GetMap("elements").Set("image", ycrdt.NewYMap(map[string]any{"type": "image", "fileId": "asset"}))
	scene.GetMap("files").Set("asset", asset.String())
	rewrite, err := ycrdt.EncodeStateAsUpdateV2(scene, nil)
	require.NoError(t, err)
	scene.GetMap("files").Set("asset", startingAsset.String())
	rewriteStarting, err := ycrdt.EncodeStateAsUpdateV2(scene, nil)
	require.NoError(t, err)
	key, snapshotKey, assetKey := f.legacyObject(t, body), f.legacyObject(t, snapshot), f.legacyObject(t, image)
	original := uuid.New()
	_, err = f.source.Exec(ctx, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($1,1,$2,$3,'Fixture file','application/octet-stream',$4,$5)`, original, bucket, key, len(body), user)
	require.NoError(t, err)
	visual := f.fileVisual(t, user, "avatar", "/api/private/rest/storage/document/"+original.String(), nil)
	_, err = f.source.Exec(ctx, `UPDATE visual SET "aspectRatio"=1.5 WHERE id=$1`, visual)
	require.NoError(t, err)

	callout := f.framedCallout(t, f.spaces[0], "whiteboard")
	defaultID, whiteboard := uuid.New(), uuid.New()
	inline := []byte{0, 0, 1, 0, 0, 0, 1, 0}
	f.exec(t, `INSERT INTO storage_aggregator(id,version,type) VALUES($1,1,'space'),($2,1,'account');
 UPDATE space SET "storageAggregatorId"=$1 WHERE id=$3;
 UPDATE account SET "storageAggregatorId"=$2 WHERE id=$4;
 UPDATE storage_bucket SET "storageAggregatorId"=$1 WHERE id=$5;
 INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize","storageAggregatorId") VALUES($6,1,'',0,$2);
 INSERT INTO profile(id,version,type,"displayName","storageBucketId") VALUES($7,1,'whiteboard','Fixture board',$6);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($8,1,$6,$9,'Snapshot','application/octet-stream',$10,$11),($12,1,$6,$13,'Image','image/png',$14,$11)`,
		spaceAggregator, accountAggregator, f.spaces[0], f.users[0].AccountID, bucket, boardBucket, boardProfile,
		bodyFile, snapshotKey, len(snapshot), user, asset, assetKey, len(image))
	f.exec(t, `INSERT INTO visual(id,version,name,uri,"profileId","minWidth","maxWidth","minHeight","maxHeight","aspectRatio","allowedTypes")
 VALUES(uuid_generate_v4(),1,'whiteboardPreview','/api/private/rest/storage/document/'||$1::uuid::text,$2,0,1000,0,1000,1,'image/png')`, asset, boardProfile)
	f.exec(t, `INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy")
 VALUES($1,1,'fixture-board','contributors','{"mode":"auto"}',$2);
 INSERT INTO callout_contribution_defaults(id,version,"whiteboardContent") VALUES($3,1,$4);
 UPDATE callout_framing SET "whiteboardId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$5);
 UPDATE callout SET "contributionDefaultsId"=$3,
 settings=jsonb_set(settings,'{contribution,allowedTypes}','["whiteboard"]') WHERE id=$5`,
		whiteboard, user, defaultID, startingBoard(t, inline), callout)
	f.exec(t, `UPDATE whiteboard SET "profileId"=$2,"contentPointer"=$3::uuid::text,"contentVersion"=4 WHERE id=$1;
 INSERT INTO import_preparation.document_rewrite VALUES
 ('whiteboard',$1,$4,jsonb_build_array(jsonb_build_object('source_id',$5::uuid,'file_id',$5::uuid)),'{"live":1,"reused":1}',NULL),
 ('callout_contribution_defaults',$6,$8,jsonb_build_array(jsonb_build_object('source_id',$5::uuid,'file_id',$7::uuid)),'{"live":1,"minted":1}',NULL)`,
		whiteboard, boardProfile, bodyFile, rewrite, asset, defaultID, startingAsset, rewriteStarting)
	f.bindDSNs(t)
	log, err := f.run(t)
	require.NoError(t, err, string(log))
	var digest []byte
	var ratio float64
	require.NoError(t, f.target.QueryRow(ctx, `
 SELECT f.content_hash,(f.content_metadata->>'imageAspectRatio')::numeric FROM file f
 JOIN profile p ON p.avatar_file_id=f.id AND f.owner_entity_id=p.entity_id
 WHERE f.id=$1 AND p.entity_id=$2 AND f.created_by=$2 AND f.bucket_id=$2`, original, user).Scan(&digest, &ratio))
	want := sha256.Sum256(body)
	require.Equal(t, want[:], digest)
	require.Equal(t, 1.5, ratio)
	var version int
	var copiedAsset uuid.UUID
	var checkpoint string
	require.NoError(t, f.target.QueryRow(ctx, `
 SELECT b.name,d.content_version,asset.id FROM document d JOIN file f ON f.id=d.content_file_id JOIN blob b USING(content_hash)
 JOIN entity e ON e.id=d.id
 JOIN file asset ON asset.owner_entity_id=d.id AND asset.id<>f.id AND asset.content_hash=(SELECT content_hash FROM file WHERE id=$3)
 WHERE e.parent_id=$1 AND d.role='response_default' AND f.owner_entity_id=d.id AND f.bucket_id=d.id AND f.created_by=$2`, callout, user, asset).Scan(&checkpoint, &version, &copiedAsset))
	require.NotEqual(t, asset, copiedAsset)
	require.Equal(t, uuid.Version(7), copiedAsset.Version())
	saved := ycrdt.NewDoc("saved-import")
	defer saved.Destroy()
	require.NoError(t, ycrdt.ApplyUpdateV2(saved, f.storedObject(t, checkpoint), nil))
	require.Equal(t, copiedAsset.String(), saved.GetMap("files").Get("asset"))
	require.Equal(t, 1, version)
	require.NoError(t, f.target.QueryRow(ctx, `SELECT f.content_hash,d.content_version
 FROM document d JOIN file f ON f.id=d.content_file_id
 JOIN file asset ON asset.owner_entity_id=d.id AND asset.bucket_id=d.id
 WHERE d.id=$1 AND f.id=$2 AND f.bucket_id=d.id AND d.preview_file_id=asset.id AND asset.id=$3`, whiteboard, bodyFile, asset).Scan(&digest, &version))
	want = sha256.Sum256(rewrite)
	require.Equal(t, want[:], digest)
	require.Equal(t, 4, version)
	var mode, updater string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT a.value->>'mode',m.name FROM entity_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id JOIN entity_marker m ON m.entity_id=a.updated_by
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='preview_settings'`, whiteboard).Scan(&mode, &updater))
	require.Equal(t, "auto", mode)
	require.Equal(t, "legacy-unrecorded-updater", updater)
}

func TestImporterPreservesSeparateGalleryUploads(t *testing.T) {
	f := newImportFixture(t, "Gallery owner")
	owner := f.framedCallout(t, f.spaces[0], "media_gallery")
	actor := f.users[0].ID
	gallery, bucket, original := uuid.New(), uuid.New(), uuid.New()
	const body = "same image bytes"
	key := f.legacyObject(t, []byte(body))

	sourceURI := "/api/private/rest/storage/document/" + original.String()
	first := uuid.MustParse("00000000-0000-4000-8000-000000000103")
	second := uuid.MustParse("00000000-0000-4000-8000-000000000101")
	last := uuid.MustParse("00000000-0000-4000-8000-000000000102")
	f.exec(t, `INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'image/png',1000);
 INSERT INTO media_gallery(id,version,"storageBucketId","createdBy") VALUES($2,1,$1,$3);
 UPDATE callout_framing SET "mediaGalleryId"=$2 WHERE id=(SELECT "framingId" FROM callout WHERE id=$4);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy","createdDate",content_metadata)
 VALUES($5,1,$1,$6,'Gallery original','image/png',$7,$3,'2022-05-01 00:00:00+00','{"fixture":true}');
 INSERT INTO visual(id,version,name,uri,"mediaGalleryId","minWidth","maxWidth","minHeight","maxHeight","aspectRatio","allowedTypes","alternativeText","sortOrder","createdDate")
 VALUES($8,1,'mediaGalleryImage',$11,$2,0,1000,0,1000,1.1,'image/png','First',2,'2022-05-01 00:00:01+00'),
       ($9,1,'mediaGalleryImage',$11,$2,0,1000,0,1000,1.2,'image/png','Middle',10,'2022-05-01 00:00:02+00'),
       ($10,1,'mediaGalleryImage',$11,$2,0,1000,0,1000,1.3,'image/png','Last',NULL,'2022-05-01 00:00:03+00')`,
		bucket, gallery, actor, owner, original, key, len(body), first, second, last, sourceURI)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var ids []uuid.UUID
	var positions []int
	var labels []string
	var ratios []float64
	var dates []time.Time
	var blobCount, totalSize int64
	var preservedFacts bool
	digest := sha256.Sum256([]byte(body))
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(f.id ORDER BY r.sort_order),array_agg(r.sort_order ORDER BY r.sort_order),
 array_agg(r.alt ORDER BY r.sort_order),array_agg(r.aspect_ratio ORDER BY r.sort_order),array_agg(r.created_at ORDER BY r.sort_order),
 (SELECT count(*) FROM blob),sum(f.size),bool_and(f.bucket_id=$1 AND f.content_hash=$3 AND f.created_by=$2
  AND f.name='Gallery original' AND r.display_name=f.name AND f.created_at='2022-05-01 00:00:00+00' AND f.content_metadata @> '{"fixture":true}')
 FROM gallery_item r JOIN file f ON f.id=r.file_id AND f.owner_entity_id=r.owner_entity_id
 WHERE r.owner_entity_id=$1`, owner, actor, digest[:]).
		Scan(&ids, &positions, &labels, &ratios, &dates, &blobCount, &totalSize, &preservedFacts))
	require.Len(t, ids, 3)
	require.Equal(t, original, ids[0])
	require.NotEqual(t, ids[1], ids[2])
	require.Equal(t, uuid.Version(7), ids[1].Version())
	require.Equal(t, uuid.Version(7), ids[2].Version())
	require.Equal(t, []int{0, 1, 2}, positions)
	require.Equal(t, []string{"First", "Middle", "Last"}, labels)
	require.Equal(t, []float64{1.1, 1.2, 1.3}, ratios)
	for i, date := range dates {
		require.Equal(t, time.Date(2022, 5, 1, 0, 0, i+1, 0, time.UTC), date.UTC())
	}
	require.EqualValues(t, 1, blobCount)
	require.EqualValues(t, 3*len(body), totalSize)
	require.True(t, preservedFacts)

	var report struct{ Counts receipt.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 2, report.Counts["FIL04/gallery_copies"].Written)
	require.ElementsMatch(t, ids[1:], report.Counts["FIL04/gallery_copies"].AlteredIDs)
	require.ElementsMatch(t, []receipt.FileCopy{
		{SourceID: original, TargetID: ids[1], OwnerID: owner, CarrierID: &second, Reason: "distinct_gallery_entry"},
		{SourceID: original, TargetID: ids[2], OwnerID: owner, CarrierID: &last, Reason: "distinct_gallery_entry"},
	}, report.Counts["import_created_file/copy"].FileCopies)
	require.EqualValues(t, 1, report.Counts["file"].Written)
	require.EqualValues(t, 3, report.Counts["canonical_file"].Written)
}
