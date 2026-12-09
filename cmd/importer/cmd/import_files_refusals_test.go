package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

func TestImporterOneFilePerOwner(t *testing.T) {
	f := newImportFixture(t, "File uses", "Link owner")
	user := f.users[0].ID
	bucket := f.fileBucket(t, user)
	asset, unused, temporary, linkOnly, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	linkOwner := f.users[1].ID
	request := f.addMembershipHistory(t)[0]
	answerImage := uuid.New()
	answer := "![answer](/api/private/rest/storage/document/" + answerImage.String() + ")"
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($1,1,$2,$3,'Answer','image/png',12,$4);
 UPDATE nvp SET name=$6,value=$6 WHERE "sortOrder"=-2 AND id IN
 (SELECT "nvpId" FROM application_questions WHERE "applicationId"=$5)`,
		answerImage, bucket, f.legacyObject(t, []byte("answer bytes")), user, request.ID, answer)
	data := []byte("the shared legacy asset")
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy","temporaryLocation") VALUES
 ($1,1,NULL,$4,'Shared','image/png',$5,$7,false),($2,1,NULL,$6,'Unused','image/png',$5,$7,false),
 ($3,1,$8,$4,'Temporary','image/png',$5,$7,true),($9,1,$8,$10,'Link-only source','text/plain',12,$7,false),
 ($11,1,NULL,repeat('0',64),'Missing image','image/png',1,$7,false)`,
		asset, unused, temporary, f.legacyObject(t, data), len(data), f.legacyObject(t, []byte("leftover")), user, bucket,
		linkOnly, f.legacyObject(t, []byte("link only")), missing)
	f.fileVisual(t, user, "avatar", "/api/files/"+answerImage.String(), nil)
	f.exec(t, `INSERT INTO reference(id,version,"profileId",name,uri)
 SELECT uuid_generate_v4(),1,"profileId",'Copied reference','/api/private/rest/storage/document/'||$2::uuid::text FROM actor WHERE id=$1
 UNION ALL SELECT uuid_generate_v4(),1,"profileId",'Sole use','/api/files/'||$3::uuid::text FROM actor WHERE id=$1`, linkOwner, answerImage, linkOnly)

	// Set IMPORTER_WB_REHOME=1 after npm ci to mount the real offline preparation.
	actualPreparation := os.Getenv("IMPORTER_WB_REHOME") == "1"
	if !actualPreparation {
		f.exec(t, `CREATE SCHEMA import_preparation;
 CREATE TABLE import_preparation.document_rewrite(source_table text,source_id uuid,snapshot bytea,assets jsonb,counts jsonb,refusal text)`)
	}

	doc := ycrdt.NewDoc("imported-board")
	defer doc.Destroy()
	external := "https://external.fixture/api/private/rest/storage/document/" + asset.String()
	doc.GetMap("files").Set("asset", asset.String())
	doc.GetMap("elements").Set("image", ycrdt.NewYMap(map[string]any{"id": "image", "type": "image", "fileId": "asset", "index": "a0"}))
	doc.GetMap("files").Set("external", external)
	doc.GetMap("elements").Set("external-image", ycrdt.NewYMap(map[string]any{"id": "external-image", "type": "image", "fileId": "external", "index": "a1"}))
	doc.GetMap("files").Set("missing", missing.String())
	doc.GetMap("elements").Set("missing-image", ycrdt.NewYMap(map[string]any{"id": "missing-image", "type": "image", "fileId": "missing", "index": "a2"}))
	doc.GetMap("notes").Set("legacy-id", asset.String())
	snapshot, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	require.NoError(t, err)
	sourceKey := f.legacyObject(t, snapshot)
	stagedAsset, stagedMissing := uuid.New(), uuid.New()
	doc.GetMap("files").Set("asset", stagedAsset.String())
	doc.GetMap("files").Set("missing", stagedMissing.String())
	prepared, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	require.NoError(t, err)
	boards := []uuid.UUID{uuid.New(), uuid.New()}
	proper := uuid.New()
	for i, board := range boards {
		callout := f.framedCallout(t, f.spaces[0], "whiteboard")
		boardBucket, profile, body := uuid.New(), uuid.New(), uuid.New()
		f.exec(t, `INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'',0);
 INSERT INTO profile(id,version,type,"displayName","storageBucketId") VALUES($2,1,'whiteboard','Imported board',$1);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($3,1,$1,$7,'Snapshot','application/octet-stream',$8,$5);
 INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy","profileId","contentPointer","contentVersion","updatedDate")
 VALUES($4,1,'imported-board','contributors','{"mode":"auto"}',$5,$2,$3::uuid::text,1,$9::timestamptz);
 UPDATE callout_framing SET "whiteboardId"=$4 WHERE id=(SELECT "framingId" FROM callout WHERE id=$6)`,
			boardBucket, profile, body, board, user, callout, sourceKey, len(snapshot),
			[]string{"2020-01-01T01:00:00Z", "2021-01-01T01:00:00Z"}[i])
		if i == 0 {
			f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($1,1,$2,$3,'Proper image','image/png',$4,$5)`, proper, boardBucket, f.legacyObject(t, data), len(data), user)
		}
		if !actualPreparation {
			f.exec(t, `INSERT INTO import_preparation.document_rewrite
 VALUES('whiteboard',$1,$2,jsonb_build_array(
  jsonb_build_object('source_id',$3::uuid,'file_id',$3::uuid,'staging_id',$5::uuid),
  jsonb_build_object('source_id',$4::uuid,'file_id',$4::uuid,'staging_id',$6::uuid)),'{"live":3,"locatorless":1}',NULL)`,
				board, prepared, asset, missing, stagedAsset, stagedMissing)
		}
	}

	f.bindDSNs(t)
	if actualPreparation {
		dsn := filepath.Join(f.dir, "source.dsn")
		preparation := filepath.Join(f.root, "cmd", "importer", "offline", "wb-rehome", "rehome.cjs")
		prep := exec.CommandContext(t.Context(), "node", preparation, dsn, dsn, filepath.Join(f.dir, "blobs")) // #nosec G204 -- opt-in test fixture.
		prepOutput, prepErr := prep.CombinedOutput()
		require.NoError(t, prepErr, string(prepOutput))
	}
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	ctx := t.Context()
	hash := sha256.Sum256(data)
	for i, board := range boards {
		var file, placedBucket uuid.UUID
		var saved string
		require.NoError(t, f.target.QueryRow(ctx, `SELECT asset.id,asset.bucket_id,b.name
 FROM document d JOIN file body ON body.id=d.content_file_id JOIN blob b ON b.content_hash=body.content_hash
 JOIN file asset ON asset.owner_entity_id=d.id AND asset.content_hash=$2 WHERE d.id=$1`,
			board, hash[:]).Scan(&file, &placedBucket, &saved))
		require.Equal(t, board, placedBucket)
		if i == 0 {
			require.Equal(t, asset, file, "the first use of a bucket-less file keeps the source ID")
		} else {
			require.NotEqual(t, asset, file)
			require.Equal(t, uuid.Version(7), file.Version())
		}
		read := ycrdt.NewDoc("read-saved-board")
		require.NoError(t, ycrdt.ApplyUpdateV2(read, f.storedObject(t, saved), nil))
		require.Equal(t, file.String(), read.GetMap("files").Get("asset"))
		require.Equal(t, missing.String(), read.GetMap("files").Get("missing"))
		require.Equal(t, external, read.GetMap("files").Get("external"))
		require.Equal(t, asset.String(), read.GetMap("notes").Get("legacy-id"))
		read.Destroy()
	}

	var ok bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM link l JOIN file copied ON copied.id=l.file_id JOIN file original ON original.id=$2
  WHERE l.owner_entity_id=$1 AND copied.owner_entity_id=$1 AND copied.bucket_id=$1 AND copied.id<>original.id
   AND copied.content_hash=original.content_hash AND l.uri='/api/files/'||copied.id::text
   AND original.owner_entity_id=$5 AND original.bucket_id=$5)
 AND NOT EXISTS(SELECT FROM file WHERE id IN ($3,$4,$7,$8))
 AND EXISTS(SELECT FROM link l JOIN file original ON original.id=l.file_id
  WHERE l.owner_entity_id=$1 AND l.uri='/api/files/'||$6::uuid::text AND l.file_id=$6
   AND original.owner_entity_id=$1 AND original.bucket_id=$1)`,
		linkOwner, answerImage, unused, temporary, user, linkOnly, missing, proper).Scan(&ok))
	require.True(t, ok)
	var question string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT m.answers->0->>'question',
 m.answers->0->>'value'='![answer](/api/files/'||copied.id::text||')' AND (m.answers->0->>'sort_order')::integer=-2
 FROM membership_request m JOIN file copied ON copied.owner_entity_id=m.id
 JOIN file original ON original.id=$2 AND original.content_hash=copied.content_hash WHERE m.id=$1`, request.ID, answerImage).Scan(&question, &ok))
	require.Equal(t, answer, question)
	require.True(t, ok)
	var report struct{ Counts receipt.Report }
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, []uuid.UUID{temporary}, report.Counts["FIL02"].Refusals["unattached_temporary"].IDs)
}
