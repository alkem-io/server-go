package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const preparedCaptureLabel = "acceptance-20260101T000000Z"

func TestImporterPreMigratedStorage(t *testing.T) {
	f := newImportFixture(t, "Prepared file owner")
	ctx := t.Context()
	owner := f.users[0].ID
	bucket := f.fileBucket(t, owner)
	asset, missing, body, board := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="12" height="6"/>`)
	assetKey, missingKey := legacyName(svg), legacyName([]byte("missing image"))
	mismatchKey := legacyName([]byte("another legacy name for the SVG bytes"))

	scene := ycrdt.NewDoc("prepared-board")
	defer scene.Destroy()
	scene.GetMap("files").Set("asset", asset.String())
	scene.GetMap("elements").Set("image", ycrdt.NewYMap(map[string]any{"id": "image", "type": "image", "fileId": "asset", "index": "a0"}))
	snapshot, err := ycrdt.EncodeStateAsUpdateV2(scene, nil)
	require.NoError(t, err)
	snapshotKey := legacyName(snapshot)
	callout := f.framedCallout(t, f.spaces[0], "whiteboard")
	boardBucket := uuid.New()
	f.exec(t, `INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($12,1,'',0);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($1,1,$5,$6,'SVG','image/png',0,$7),($2,1,$5,$8,'Missing','image/png',0,$7),
 ($3,1,$12,$9,'Board body','application/octet-stream',0,$7);
 INSERT INTO profile(id,version,type,"displayName","storageBucketId") VALUES($11,1,'whiteboard','Imported board',$12);
 INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy","profileId","contentPointer","contentVersion")
 VALUES($4,1,'prepared-board','contributors','{"mode":"auto"}',$7,$11,$3::uuid::text,1);
 UPDATE callout_framing SET "whiteboardId"=$4 WHERE id=(SELECT "framingId" FROM callout WHERE id=$10)`,
		asset, missing, body, board, bucket, assetKey, owner, missingKey, snapshotKey, callout, uuid.New(), boardBucket)
	f.fileVisual(t, owner, "avatar", "/api/files/"+asset.String(), nil)
	f.fileVisual(t, owner, "banner", "/api/files/"+missing.String(), nil)

	targets, ledger := preparedStorageFixture(t, f)
	assetName := preparedBlob(t, ledger, targets, assetKey, svg, true, new(true))
	bodyName := preparedBlob(t, ledger, targets, snapshotKey, snapshot, false, new(true))
	preparedBlob(t, ledger, targets, mismatchKey, svg, true, new(false))
	const cid = "QmYwAPJzv5CZsnA625s3Xf2nemtYgPpHdWEz79ojWnPbdG"
	preparedBlob(t, ledger, targets, cid, svg, true, nil)
	_, err = ledger.Exec(ctx, `INSERT INTO file_migration.name_map(legacy_key,status) VALUES($1,'missing')`, missingKey)
	require.NoError(t, err)
	preparedConfig := sealStorageFixture(t, f, ledger, targets, 4, 1)
	stamp := time.Unix(1_600_000_000, 0)
	for _, target := range targets {
		require.NoError(t, os.Chtimes(filepath.Join(target.Endpoint, storage.BlobPath(assetName)), stamp, stamp))
	}

	f.bindDSNs(t)
	sourceFile := filepath.Join(f.dir, "source.dsn")
	stage := filepath.Join(f.dir, "prepared-document-snapshots")
	stageArgs := []string{"stage-document-snapshots", "--source-dsn-file", sourceFile,
		"--file-storage-config", filepath.Join(f.dir, "storage.json"), "--pre-migrated-storage-config", preparedConfig, "--out-dir", stage}
	var stagingOutput bytes.Buffer
	_, err = ledger.Exec(ctx, `UPDATE file_migration.name_map SET size_bytes=size_bytes+1 WHERE legacy_key=$1`, snapshotKey)
	require.NoError(t, err)
	require.ErrorContains(t, run(ctx, stageArgs, &stagingOutput), "mapping digest or counts differ")
	require.NoDirExists(t, stage)
	_, err = ledger.Exec(ctx, `UPDATE file_migration.name_map SET size_bytes=size_bytes-1 WHERE legacy_key=$1`, snapshotKey)
	require.NoError(t, err)
	_, err = ledger.Exec(ctx, `UPDATE file_migration.name_map SET sha256=decode('00','hex') WHERE legacy_key=$1`, snapshotKey)
	require.NoError(t, err)
	sealStorageFixture(t, f, ledger, targets, 4, 1)
	require.ErrorContains(t, run(ctx, stageArgs, &stagingOutput), "invalid pre-migrated mapping for")
	require.NoDirExists(t, stage)
	digest := sha256.Sum256(snapshot)
	_, err = ledger.Exec(ctx, `UPDATE file_migration.name_map SET sha256=$1 WHERE legacy_key=$2`, digest[:], snapshotKey)
	require.NoError(t, err)
	sealStorageFixture(t, f, ledger, targets, 4, 1)
	snapshotPath := filepath.Join(targets[0].Endpoint, storage.BlobPath(bodyName))
	require.NoError(t, os.WriteFile(snapshotPath, []byte("corrupt prepared snapshot"), 0o600))
	require.ErrorContains(t, run(ctx, stageArgs, &stagingOutput), "verify prepared document snapshot")
	require.NoDirExists(t, stage)
	require.NoError(t, os.WriteFile(snapshotPath, snapshot, 0o600))
	require.NoError(t, run(ctx, stageArgs, &stagingOutput))
	require.Contains(t, stagingOutput.String(), "document snapshots staged 1, confirmed missing 0")
	staged, err := os.ReadFile(filepath.Join(stage, snapshotKey)) // #nosec G304 -- fixture content key.
	require.NoError(t, err)
	require.Equal(t, snapshot, staged)
	require.NoFileExists(t, filepath.Join(stage, assetKey), "only document bodies are read at preparation time")
	if os.Getenv("IMPORTER_WB_REHOME") == "1" {
		preparation := filepath.Join(f.root, "cmd", "importer", "offline", "wb-rehome", "rehome.cjs")
		output, err := exec.CommandContext(ctx, "node", preparation, sourceFile, sourceFile, stage, preparedConfig).CombinedOutput() // #nosec G204 -- private fixture and checked-in preparer.
		require.NoError(t, err, string(output))
		var assets int
		require.NoError(t, f.source.QueryRow(ctx, `SELECT jsonb_array_length(assets) FROM import_preparation.document_rewrite WHERE source_id=$1`, board).Scan(&assets))
		require.Equal(t, 1, assets)
	}

	require.NoError(t, os.Remove(filepath.Join(f.dir, "legacy-storage.json")))
	output, err := f.run(t, "--legacy-storage-file=", "--pre-migrated-storage-config", preparedConfig)
	require.NoError(t, err, string(output))
	var mime, name string
	var size int64
	require.NoError(t, f.target.QueryRow(ctx, `SELECT f.mime,b.name,f.size FROM file f JOIN blob b USING(content_hash)
 WHERE f.id=$1 AND b.committed`, asset).Scan(&mime, &name, &size))
	require.Equal(t, "image/svg+xml", mime)
	require.Equal(t, assetName, name)
	require.EqualValues(t, len(svg), size)
	var blobCount, present, missingFiles int
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(DISTINCT b.name),count(*) FROM blob b JOIN blob_replica r USING(content_hash)
 WHERE b.name=ANY($1) AND r.state='present'`, []string{assetName, bodyName}).Scan(&blobCount, &present))
	require.Equal(t, 2, blobCount, "two legacy names sharing the SVG bytes make one blob")
	require.Equal(t, 4, present, "both prepared blobs have a present row for each of the two targets")
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, missing).Scan(&missingFiles))
	require.Zero(t, missingFiles)
	report := f.report(t)
	require.Equal(t, []string{missingKey}, report["EXT02/legacy_missing"].SourceObjectKeys)
	require.Equal(t, []string{mismatchKey}, report["EXT02/legacy_volume_name_mismatch"].SourceObjectKeys)
	require.EqualValues(t, 1, report["EXT02/legacy_cid_ignored"].Skipped)
	require.EqualValues(t, 2, report["EXT02/pre_migrated_unique_blobs"].Written)
	if os.Getenv("IMPORTER_WB_REHOME") == "1" {
		var contentName string
		require.NoError(t, f.target.QueryRow(ctx, `SELECT b.name FROM document d JOIN file f ON f.id=d.content_file_id
 JOIN blob b USING(content_hash) WHERE d.id=$1`, board).Scan(&contentName))
		require.NotEqual(t, bodyName, contentName, "a document rewrite publishes its new bytes normally")
		for _, target := range targets {
			require.FileExists(t, filepath.Join(target.Endpoint, storage.BlobPath(contentName)))
		}
	}
	for _, target := range targets {
		info, err := os.Stat(filepath.Join(target.Endpoint, storage.BlobPath(assetName)))
		require.NoError(t, err)
		require.Equal(t, stamp.Unix(), info.ModTime().Unix(), "prepared bytes were not rewritten")
	}
}

func TestImporterAdoptsPreparedS3WithoutBlobRequests(t *testing.T) {
	f := newImportFixture(t, "Prepared S3 file owner")
	owner := f.users[0].ID
	body := []byte("prepared S3 object")
	key := legacyName(body)
	id := uuid.New()
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($1,1,$2,$3,'Prepared object','application/octet-stream',$4,$5)`, id, f.fileBucket(t, owner), key, len(body), owner)
	f.fileVisual(t, owner, "avatar", "/api/files/"+id.String(), nil)

	var objectRequests atomic.Int64
	var bucketChecks atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodHead && (req.URL.Path == "/prepared" || req.URL.Path == "/prepared/") {
			bucketChecks.Add(1)
			return
		}
		objectRequests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	t.Setenv("FILE_STORAGE_CREDENTIALS", `{"backup":{"access_key":"fixture","secret_key":"fixture","region":"us-east-1","sse":false}}`)
	targets, ledger := preparedStorageFixture(t, f)
	name := preparedBlob(t, ledger, targets[:1], key, body, false, new(true))
	targets[1] = app.FileStorageTarget{Name: "backup", Kind: "s3", Endpoint: server.URL, Bucket: "prepared"}
	writePreparedFixtureJSON(t, filepath.Join(f.dir, "storage.json"), targets)
	config := sealStorageFixture(t, f, ledger, targets, 1, 0)
	f.bindDSNs(t)
	output, err := f.run(t, "--legacy-storage-file=", "--pre-migrated-storage-config", config)
	require.NoError(t, err, string(output))
	require.Positive(t, bucketChecks.Load())
	require.Zero(t, objectRequests.Load(), "adoption neither reads nor writes the sealed S3 objects")
	var state string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT r.state FROM blob b JOIN blob_replica r USING(content_hash)
 WHERE b.name=$1 AND r.target='backup'`, name).Scan(&state))
	require.Equal(t, "present", state)
}

func TestImporterRefusesIncompletePreMigratedStorage(t *testing.T) {
	f := newImportFixture(t, "Prepared file owner")
	ctx := t.Context()
	owner := f.users[0].ID
	file, key := uuid.New(), legacyName([]byte("source capture references an uncovered object"))
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($1,1,$2,$3,'Uncovered','image/png',0,$4)`, file, f.fileBucket(t, owner), key, owner)
	f.fileVisual(t, owner, "avatar", "/api/files/"+file.String(), nil)
	targets, ledger := preparedStorageFixture(t, f)
	preparedConfig := sealStorageFixture(t, f, ledger, targets, 0, 0)
	f.bindDSNs(t)
	wrongCapture := filepath.Join(f.dir, "wrong-capture.json")
	writePreparedFixtureJSON(t, wrongCapture, map[string]string{
		"manifest_file": "manifest.json", "mapping_dsn_file": "mapping.dsn", "capture_id": "acceptance-20260102T000000Z",
	})
	_, err := f.run(t, "--legacy-storage-file=", "--pre-migrated-storage-config", wrongCapture)
	require.ErrorContains(t, err, "capture mismatch")
	wrongTargets := filepath.Join(f.dir, "wrong-targets.json")
	writePreparedFixtureJSON(t, wrongTargets, targets[:1])
	_, err = f.run(t, "--legacy-storage-file=", "--pre-migrated-storage-config", preparedConfig, "--file-storage-config", wrongTargets)
	require.ErrorContains(t, err, "manifest targets differ")
	_, err = f.run(t, "--legacy-storage-file=", "--pre-migrated-storage-config", preparedConfig)
	require.ErrorContains(t, err, "pre-migrated mapping is missing 1 legacy file keys")
	require.NoFileExists(t, f.output)
	var blobs int
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM blob`).Scan(&blobs))
	require.Zero(t, blobs)
}

func preparedStorageFixture(t *testing.T, f *importFixture) ([]app.FileStorageTarget, *pgxpool.Pool) {
	t.Helper()
	targets := []app.FileStorageTarget{
		{Name: "fixture", Kind: "fs", Endpoint: filepath.Join(f.dir, "targets", "fixture")},
		{Name: "backup", Kind: "fs", Endpoint: filepath.Join(f.dir, "targets", "backup")},
	}
	require.NoError(t, os.Mkdir(targets[1].Endpoint, 0o700))
	writePreparedFixtureJSON(t, filepath.Join(f.dir, "storage.json"), targets)
	ledger := testkit.EmptyDatabase(t)
	_, err := ledger.Exec(t.Context(), `CREATE SCHEMA file_migration;
 CREATE TABLE file_migration.name_map(legacy_key text PRIMARY KEY, status text NOT NULL, sha256 bytea,
  size_bytes bigint, is_svg boolean, legacy_sha3_matches boolean)`)
	require.NoError(t, err)
	writeFixtureDSN(t, filepath.Join(f.dir, "mapping.dsn"), ledger)
	return targets, ledger
}

func preparedBlob(t *testing.T, ledger *pgxpool.Pool, targets []app.FileStorageTarget, key string, body []byte, svg bool, matches *bool) string {
	t.Helper()
	digest := sha256.Sum256(body)
	name := hex.EncodeToString(digest[:])
	_, err := ledger.Exec(t.Context(), `INSERT INTO file_migration.name_map(legacy_key,status,sha256,size_bytes,is_svg,legacy_sha3_matches)
 VALUES($1,'ready',$2,$3,$4,$5)`, key, digest[:], len(body), svg, matches)
	require.NoError(t, err)
	for _, target := range targets {
		writeReplicaObject(t, target.Endpoint, storage.BlobPath(name), body)
	}
	return name
}

func sealStorageFixture(t *testing.T, f *importFixture, ledger *pgxpool.Pool, targets []app.FileStorageTarget, ready, missing int) string {
	t.Helper()
	conn, err := ledger.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	digest := sha256.New()
	_, err = conn.Conn().PgConn().CopyTo(t.Context(), digest, `COPY (SELECT legacy_key,status,encode(sha256,'hex'),size_bytes,is_svg,legacy_sha3_matches
 FROM file_migration.name_map ORDER BY legacy_key COLLATE "C") TO STDOUT WITH (FORMAT text)`)
	require.NoError(t, err)
	writePreparedFixtureJSON(t, filepath.Join(f.dir, "manifest.json"), map[string]any{
		"version": 1, "capture_id": preparedCaptureLabel, "mapping_sha256": hex.EncodeToString(digest.Sum(nil)),
		"targets": targets, "ready": ready, "missing": missing,
	})
	path := filepath.Join(f.dir, "prepared-storage.json")
	writePreparedFixtureJSON(t, path, map[string]string{
		"manifest_file": "manifest.json", "mapping_dsn_file": "mapping.dsn", "capture_id": preparedCaptureLabel,
	})
	return path
}

func writePreparedFixtureJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
