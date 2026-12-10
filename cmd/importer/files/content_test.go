package files

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestRewriteImportedFilesForTwoOwnersSharingABucket(t *testing.T) {
	ctx := t.Context()
	db := testkit.RegistryDatabase(t)
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var child, bucket uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id,entity_bucket(id) FROM entity WHERE entity_type='forum_category' ORDER BY id LIMIT 1`).Scan(&child, &bucket))
	require.Equal(t, entity.PlatformID, bucket)
	original, absent, withoutBucket := uuid.New(), uuid.New(), uuid.New()
	uploadLink, foreignLink := uuid.New(), uuid.New()
	_, err = tx.Exec(ctx, `
 ALTER TABLE profile DISABLE TRIGGER USER;
 ALTER TABLE file DISABLE TRIGGER USER;
 ALTER TABLE link DISABLE TRIGGER USER;
 CREATE TEMP TABLE import_file_owners(file_id uuid NOT NULL,owner_id uuid NOT NULL,PRIMARY KEY(file_id,owner_id)) ON COMMIT DROP;
 CREATE TEMP TABLE import_document_rewrites(document_id uuid PRIMARY KEY,snapshot bytea,assets jsonb,
  counts jsonb,refusal text,applied boolean,source_table text DEFAULT 'whiteboard') ON COMMIT DROP;
 CREATE TEMP TABLE import_file_destinations(source_id uuid,owner_id uuid,bucket_id uuid,file_id uuid,
  PRIMARY KEY(source_id,owner_id)) ON COMMIT DROP;
 CREATE TEMP TABLE import_request_answers(request_id uuid,source_id uuid,question text,value text,sort_order integer,used_at timestamptz) ON COMMIT DROP;
 CREATE TEMP TABLE import_post_phases(payload jsonb) ON COMMIT DROP;
 CREATE TEMP TABLE import_post_kinds(payload jsonb) ON COMMIT DROP;
 INSERT INTO blob(content_hash,name,size,committed) VALUES(decode(repeat('ab',32),'hex'),repeat('cd',32),4,true);
 UPDATE profile SET description='![image](/api/private/rest/storage/document/'||$1::uuid::text||
  ') [pointer](/api/private/rest/storage/document/'||$1::uuid::text||
  ') [missing](/api/private/rest/storage/document/'||$2::uuid::text||')' WHERE entity_id IN (platform_id(),$5);
 UPDATE profile SET updated_at='2020-01-01T00:00:00Z',description=description||
 ' ![verified](https://legacy.fixture/api/private/rest/storage/document/'||$1::uuid::text||')'||
 ' ![external](https://external.fixture/api/private/rest/storage/document/'||$1::uuid::text||')'||
 ' ![earliest](/api/private/rest/storage/document/'||$6::uuid::text||')' WHERE entity_id=$5;
 INSERT INTO link(id,owner_entity_id,role,uri,created_by,description) VALUES
 ($3,platform_id(),(SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='cta' AND kind='link_role'),'/api/private/rest/storage/document/'||$1::uuid::text,platform_id(),NULL),
 ($4,$5,(SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='cta' AND kind='link_role'),'/api/private/rest/storage/document/'||$1::uuid::text,platform_id(),
  '![caption](/api/private/rest/storage/document/'||$1::uuid::text||')')`,
		pgx.QueryExecModeSimpleProtocol, original, absent, uploadLink, foreignLink, child, withoutBucket)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, fileUseInputSQL)
	require.NoError(t, err)
	settings := filepath.Join(t.TempDir(), "legacy-storage.json")
	require.NoError(t, os.WriteFile(settings, []byte(`{"volume":"/fixture","replicas":[],"legacy_origins":["https://legacy.fixture"]}`), 0o600))
	_, err = prepareLegacyLocator(ctx, tx, settings)
	require.NoError(t, err)
	legacy := file{ID: original, Bucket: bucket, BucketOwner: bucket}
	input := projection{Files: []file{legacy, {ID: withoutBucket}}, References: []reference{
		{Owner: bucket, Bucket: bucket, File: &withoutBucket, CreatedAt: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)},
	}}
	require.NoError(t, deriveCarrierUses(ctx, tx, input))
	planned, err := planFileUses(ctx, tx, input.Files, receipt.Report{})
	require.NoError(t, err)
	require.Len(t, planned, 4)
	require.Equal(t, legacy.ID, planned[0].ID)
	require.Equal(t, bucket, planned[0].OwnerID)
	require.Equal(t, withoutBucket, planned[1].ID)
	require.Equal(t, child, planned[1].OwnerID, "the earlier profile use keeps a file with no legacy bucket")
	copied := planned[2]
	require.Equal(t, uuid.Version(7), copied.ID.Version())
	require.Equal(t, child, copied.OwnerID)
	require.Equal(t, bucket, copied.Bucket)
	for _, f := range planned {
		source := f.ID
		if f.SourceID != nil {
			source = *f.SourceID
		}
		_, err = tx.Exec(ctx, `
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,attachment_state,content_metadata)
 VALUES($2,$4,decode(repeat('ab',32),'hex'),'image/png',4,'fixture','attached','{"format":"image/png","format_version":1}');
 INSERT INTO import_file_destinations VALUES($1,$3,$4,$2)`,
			pgx.QueryExecModeSimpleProtocol, source, f.ID, f.OwnerID, f.Bucket)
		require.NoError(t, err)
	}
	report := receipt.Report{}
	require.NoError(t, RewriteContent(ctx, tx, report))
	var text string
	require.NoError(t, tx.QueryRow(ctx, "SELECT description FROM profile WHERE entity_id=$1", child).Scan(&text))
	require.Contains(t, text, "![image](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "![verified](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "![external](https://external.fixture/api/private/rest/storage/document/"+original.String()+")")
	require.Contains(t, text, "[pointer](/api/files/"+original.String()+")")
	require.Contains(t, text, "[missing](/api/private/rest/storage/document/"+absent.String()+")")
	require.NoError(t, CheckOneOwner(ctx, tx))
	var matches bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM link WHERE id=$1 AND file_id=$3 AND uri='/api/files/'||$3::uuid::text)
 AND EXISTS(SELECT FROM link WHERE id=$2 AND file_id=$5 AND uri='/api/files/'||$5::uuid::text
  AND description='![caption](/api/files/'||$5::uuid::text||')')
 AND EXISTS(SELECT FROM file WHERE id=$5 AND owner_entity_id=$4)
 AND NOT EXISTS(SELECT FROM file WHERE id=$3 AND owner_entity_id=$4)`,
		uploadLink, foreignLink, original, child, copied.ID).Scan(&matches))
	require.True(t, matches)
	require.EqualValues(t, 2, report["FIL02/link_uploads"].Written)
	_, err = tx.Exec(ctx, `INSERT INTO import_file_owners(owner_id,file_id) VALUES($1,$2)`, child, original)
	require.NoError(t, err)
	require.ErrorContains(t, CheckOneOwner(ctx, tx), "1 imported files have multiple owners")
}

func TestPreparedWhiteboardRewritesPublishBytesAndRefuseMissingAssets(t *testing.T) {
	ctx := t.Context()
	db := testkit.RegistryDatabase(t)
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	reused, refused, asset := uuid.New(), uuid.New(), uuid.New()
	version, otherVersion := uuid.New(), uuid.New()
	body := []byte{0, 0, 1, 0, 0, 0, 1, 0}
	_, err = tx.Exec(ctx, `
 ALTER TABLE entity DISABLE TRIGGER USER;
 ALTER TABLE document DISABLE TRIGGER USER;
 CREATE TEMP TABLE import_document_rewrites(document_id uuid PRIMARY KEY,snapshot bytea,assets jsonb,
  counts jsonb,refusal text,applied boolean NOT NULL DEFAULT false,source_table text DEFAULT 'whiteboard') ON COMMIT DROP;
 INSERT INTO entity(id,entity_type,parent_id,created_by,handle) VALUES
  ($1,'document',platform_id(),platform_id(),'fixture-board'),
  ($2,'document',platform_id(),platform_id(),'fixture-missing-asset');
 INSERT INTO document(id,doc_type,role) VALUES($1,'excalidraw','standalone'),($2,'excalidraw','standalone');
 INSERT INTO import_document_rewrites(document_id,snapshot,assets,counts,refusal,applied) VALUES
 ($1,$4,jsonb_build_array(jsonb_build_object('source_id',$3::uuid,'file_id',$3::uuid)),'{}',NULL,false),
 ($2,$4,jsonb_build_array(jsonb_build_object('source_id',$5::uuid,'file_id',$5::uuid)),'{}',NULL,false)`,
		pgx.QueryExecModeSimpleProtocol, reused, refused, asset, body, uuid.New())
	require.NoError(t, err)
	store, err := openStorage(ctx, []app.FileStorageTarget{{Name: "fixture", Kind: "fs", Endpoint: t.TempDir()}})
	require.NoError(t, err)
	rows := []file{{ID: version}, {ID: otherVersion, Hash: "original"}, {ID: asset, Bucket: entity.PlatformID}}
	refs := []reference{{Owner: reused, Slot: "version", File: &version}, {Owner: refused, Slot: "version", File: &otherVersion}}
	require.NoError(t, publishDocumentRewrites(ctx, tx, store, rows, refs, map[[2]uuid.UUID]int{{asset, reused}: 2}))
	hash := sha256.Sum256(body)
	require.Equal(t, hex.EncodeToString(hash[:]), rows[0].Hash)
	require.EqualValues(t, len(body), rows[0].Size)
	require.Equal(t, "original", rows[1].Hash)
	var accepted, rejected int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE applied),
 count(*) FILTER(WHERE refusal='unavailable_rewritten_snapshot_operand') FROM import_document_rewrites`).Scan(&accepted, &rejected))
	require.Equal(t, 1, accepted)
	require.Equal(t, 1, rejected)
}
