package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
)

// TestMain lets the test binary stand in for node: invoked as "node SCRIPT SOURCE_DSN MIGRATION_DSN TREE CONFIG KEYS" it
// records its arguments and the KEYS file and runs SCRIPT as SQL on the migration database, failing like node when
// SCRIPT is missing.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "node" {
		os.Exit(fakeNode(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeNode(args []string) int {
	script, err := os.ReadFile(args[0]) //nolint:gosec // the paths this test hands the importer
	if err == nil {
		err = os.WriteFile(args[0]+".args", []byte(strings.Join(args[1:], "\n")), 0o600) //nolint:gosec // the paths this test hands the importer
	}
	var keys []byte
	if err == nil {
		keys, err = os.ReadFile(args[len(args)-1]) //nolint:gosec // the paths this test hands the importer
	}
	if err == nil {
		err = os.WriteFile(args[0]+".keys", keys, 0o600) //nolint:gosec // the paths this test hands the importer
	}
	var dsn []byte
	if err == nil {
		dsn, err = os.ReadFile(args[2]) //nolint:gosec // the paths this test hands the importer
	}
	var conn *pgx.Conn
	if err == nil {
		conn, err = pgx.Connect(context.Background(), strings.TrimSpace(string(dsn)))
	}
	if err == nil {
		_, err = conn.Exec(context.Background(), string(script))
		err = errors.Join(err, conn.Close(context.Background()))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestImporterRunsDocumentPreparationWhenTheSourceHasNone(t *testing.T) {
	f := newImportFixture(t, "Board owner")
	ctx := t.Context()
	callout := f.framedCallout(t, f.spaces[0], "whiteboard")
	board, bucket, profile, body, image, lost := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	snapshotKey, imageKey, lostKey := f.legacyObject(t, []byte("snapshot")), f.legacyObject(t, []byte("image")), legacyName([]byte("never captured"))
	f.exec(t, `DROP SCHEMA import_preparation CASCADE;
 INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'',0);
 INSERT INTO profile(id,version,type,"displayName","storageBucketId") VALUES($2,1,'whiteboard','Board',$1);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy") VALUES
 ($3,1,$1,$6,'Snapshot','application/octet-stream',8,$5),($7,1,$1,$8,'Image','image/png',5,$5),
 ($10,1,$1,$11,'Lost image','image/png',5,$5);
 INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy","profileId","contentPointer","contentVersion")
 VALUES($4,1,'board','contributors','{"mode":"auto"}',$5,$2,$3::uuid::text,1);
 UPDATE callout_framing SET "whiteboardId"=$4 WHERE id=(SELECT "framingId" FROM callout WHERE id=$9)`,
		bucket, profile, body, board, f.users[0].ID, snapshotKey, image, imageKey, callout, lost, lostKey)
	f.bindDSNs(t)
	bin, preparer := t.TempDir(), filepath.Join(t.TempDir(), "rehome.cjs")
	t.Setenv("PATH", bin)
	empty := func() {
		t.Helper()
		var tables int
		require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema')`).Scan(&tables))
		require.Zero(t, tables, "a failed preparation stops the import before it migrates the target")
	}

	output, err := f.run(t, "--document-preparer", preparer)
	require.ErrorContains(t, err, "whiteboard and memo preparation (node "+preparer+")", string(output))
	require.ErrorContains(t, err, "executable file not found")
	empty()
	executable, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(executable, filepath.Join(bin, "node")))
	output, err = f.run(t, "--document-preparer", preparer)
	require.ErrorContains(t, err, "whiteboard and memo preparation (node "+preparer+"): exit status 1", string(output))
	empty()
	require.NoError(t, os.WriteFile(preparer, []byte(`CREATE SCHEMA import_preparation; SELECT 1/0`), 0o600))
	output, err = f.run(t, "--document-preparer", preparer)
	require.ErrorContains(t, err, "exit status 1", string(output))
	empty()

	scene := ycrdt.NewDoc("fixture-prepared")
	defer scene.Destroy()
	scene.GetMap("elements").Set("image", ycrdt.NewYMap(map[string]any{"type": "image", "fileId": "asset"}))
	scene.GetMap("files").Set("asset", image.String())
	snapshot, err := ycrdt.EncodeStateAsUpdateV2(scene, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(preparer, fmt.Appendf(nil, `CREATE SCHEMA import_preparation;
 CREATE TABLE import_preparation.document_rewrite(source_table text,source_id uuid,snapshot bytea,assets jsonb NOT NULL,
  counts jsonb NOT NULL,refusal text,PRIMARY KEY(source_table,source_id));
 INSERT INTO import_preparation.document_rewrite VALUES('whiteboard','%s',decode('%s','hex'),'[{"source_id":"%s","file_id":"%s"}]',
  '{"live":2,"absentBytes":1}',NULL)`,
		board, hex.EncodeToString(snapshot), image, image), 0o600))
	output, err = f.run(t, "--document-preparer", preparer)
	require.NoError(t, err, string(output))
	arguments, err := os.ReadFile(preparer + ".args") // #nosec G304 -- the test's own record.
	require.NoError(t, err)
	source := filepath.Join(f.dir, "source.dsn")
	parts := strings.Split(string(arguments), "\n")
	require.Equal(t, []string{source, source, filepath.Join(f.dir, "blobs"), filepath.Join(f.dir, "legacy-storage.json")}, parts[:4])
	keys, err := os.ReadFile(preparer + ".keys") // #nosec G304 -- the test's own record.
	require.NoError(t, err)
	require.Equal(t, lostKey, string(keys), "only the key the complete inventory proves absent is listed for removal")
	var placed uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT bucket_id FROM file WHERE id=$1`, image).Scan(&placed))
	require.Equal(t, board, placed, "the prepared whiteboard keeps its embedded image")
	report := f.report(t)
	require.Zero(t, report["FIL03/whiteboard_rehome"].Skipped, "no whiteboard is refused for a missing preparation")
	require.Equal(t, []uuid.UUID{lost}, report["FIL02/unused"].SkippedIDs, "only the file without bytes is dropped")
	removed := report["FIL03/whiteboard_removed_image_refs"]
	require.Equal(t, [3]int64{1, 1, 0}, [3]int64{removed.Read, removed.Written, removed.Skipped}, "the removed reference is counted")
	require.Equal(t, receipt.Refusal{Count: 1, IDs: []uuid.UUID{board}}, removed.Refusals["source_bytes_absent"], "the private receipt names the altered document")
	require.Zero(t, removed.Refusals["source_record_absent"].Count)
}

func TestImporterUsesAnExistingDocumentPreparation(t *testing.T) {
	f := newImportFixture(t, "Prepared source owner")
	f.bindDSNs(t)
	t.Setenv("PATH", t.TempDir())
	output, err := f.run(t, "--document-preparer", filepath.Join(t.TempDir(), "absent.cjs"))
	require.NoError(t, err, "the import neither needs node nor reruns the preparation: %s", output)
}
