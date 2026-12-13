package files

import (
	"testing"
	"time"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestImportedContentCanonicalizesSharedFileLocators(t *testing.T) {
	source, copyID := uuid.New(), uuid.New()
	origins := []string{"https://first.fixture", "https://second.fixture"}
	legacy := "https://second.fixture/document/" + source.String()
	external := "https://external.fixture/document/" + source.String()
	content := "[legacy](" + legacy + "?download=1#preview) [external](" + external + ")"
	sameID := func(id uuid.UUID) uuid.UUID { return id }
	require.Equal(t, "[legacy](/api/files/"+source.String()+"?download=1#preview) [external]("+external+")",
		mapContentText(content, false, origins, sameID))
	replace := func(uuid.UUID) uuid.UUID { return copyID }
	require.Equal(t, "/api/files/"+copyID.String(), mapContentText(source.String(), true, origins, replace))
	require.Equal(t, source.String(), mapContentText(source.String(), false, origins, replace))
	require.Equal(t, "/api/files/"+copyID.String()+"?download=1#preview",
		mapContentText(legacy+"?owner="+source.String()+"&download=1#preview", true, origins, replace))
	remove := func(uuid.UUID) uuid.UUID { return uuid.Nil }
	for _, image := range []string{
		"![caption](" + legacy + ")",
		"![caption]( " + legacy + " )",
		"![caption](\n <" + legacy + ">\n \"title\" \t)",
	} {
		require.Equal(t, "caption", mapContentText(image, false, origins, remove))
	}
}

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
	uploadLink, foreignLink, absentLink := uuid.New(), uuid.New(), uuid.New()
	_, err = tx.Exec(ctx, `
 ALTER TABLE profile DISABLE TRIGGER USER;
 ALTER TABLE file DISABLE TRIGGER USER;
 ALTER TABLE link DISABLE TRIGGER USER;
 CREATE TEMP TABLE import_file_owners(file_id uuid NOT NULL,owner_id uuid NOT NULL,PRIMARY KEY(file_id,owner_id)) ON COMMIT DROP;
 CREATE TEMP TABLE import_document_rewrites(document_id uuid PRIMARY KEY,snapshot bytea,assets jsonb,
  counts jsonb,refusal text,applied boolean,owner_file_unavailable integer NOT NULL DEFAULT 0,unused_managed_locator integer NOT NULL DEFAULT 0,source_table text DEFAULT 'whiteboard') ON COMMIT DROP;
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
 ' [redirect](https://external.fixture/?next=/api/files/'||$1::uuid::text||')'||
 ' [protocol-relative](//external.fixture/#next=/api/files/'||$1::uuid::text||')'||
 ' Source:[file](/api/files/'||$1::uuid::text||')'||
 ' https://external.fixture/page'||chr(160)||'[separated](/api/files/'||$1::uuid::text||')'||
 ' ![earliest](/api/private/rest/storage/document/'||$6::uuid::text||')' WHERE entity_id=$5;
 INSERT INTO link(id,owner_entity_id,role,uri,created_by,description) VALUES
 ($3,platform_id(),(SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='cta' AND kind='link_role'),'/api/private/rest/storage/document/'||$1::uuid::text,platform_id(),NULL),
 ($4,$5,(SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='cta' AND kind='link_role'),'/api/private/rest/storage/document/'||$1::uuid::text,platform_id(),
  '![caption](/api/private/rest/storage/document/'||$1::uuid::text||')'),
 ($7,$5,(SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name='cta' AND kind='link_role'),
  '/api/files/'||$2::uuid::text,platform_id(),NULL)`,
		pgx.QueryExecModeSimpleProtocol, original, absent, uploadLink, foreignLink, child, withoutBucket, absentLink)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, fileUseInputSQL)
	require.NoError(t, err)
	origins := []string{"https://legacy.fixture"}
	legacy := file{ID: original, Bucket: bucket, BucketOwner: bucket}
	input := projection{Files: []file{legacy, {ID: withoutBucket}}, References: []reference{
		{Owner: bucket, Bucket: bucket, File: &withoutBucket, CreatedAt: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)},
	}}
	require.NoError(t, deriveCarrierUses(ctx, tx, input, origins, false))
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
	require.NoError(t, prepareContentRewrites(ctx, tx, origins))
	require.NoError(t, RewriteContent(ctx, tx, report))
	var text string
	require.NoError(t, tx.QueryRow(ctx, "SELECT description FROM profile WHERE entity_id=$1", child).Scan(&text))
	require.Contains(t, text, "![image](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "![verified](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "![external](https://external.fixture/api/private/rest/storage/document/"+original.String()+")")
	require.Contains(t, text, "[redirect](https://external.fixture/?next=/api/files/"+original.String()+")")
	require.Contains(t, text, "[protocol-relative](//external.fixture/#next=/api/files/"+original.String()+")")
	require.Contains(t, text, "Source:[file](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "https://external.fixture/page\u00a0[separated](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "[pointer](/api/files/"+copied.ID.String()+")")
	require.Contains(t, text, "missing")
	require.NotContains(t, text, absent.String())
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
	var absentLinkCount int
	require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM link WHERE id=$1", absentLink).Scan(&absentLinkCount))
	require.Zero(t, absentLinkCount)
	require.EqualValues(t, 3, report["FIL02/link_uploads"].Read)
	require.EqualValues(t, 1, report["FIL02/link_removed_refs"].Refusals["source_record_unavailable"].Count)
	require.EqualValues(t, 2, report["FIL02/link_uploads"].Written)
	require.EqualValues(t, 2, report["FIL02/profile_removed_refs"].Refusals["source_record_unavailable"].Count)
	_, err = tx.Exec(ctx, `INSERT INTO import_file_owners(owner_id,file_id) VALUES($1,$2)`, child, original)
	require.NoError(t, err)
	require.ErrorContains(t, CheckOneOwner(ctx, tx), "1 imported files have multiple owners")
}

func TestPreparedWhiteboardRewritesOnlyAvailableOwnerFiles(t *testing.T) {
	ctx := t.Context()
	db := testkit.RegistryDatabase(t)
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	board, missingBody, asset, missingAsset, copied := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	version := uuid.New()
	doc := yjs.NewDoc("source")
	t.Cleanup(doc.Destroy)
	for key, id := range map[string]uuid.UUID{"kept": asset, "missing": missingAsset, "unused": asset} {
		doc.GetMap("files").Set(key, "/api/files/"+id.String())
		if key != "unused" {
			doc.GetMap("elements").Set(key, yjs.NewYMap(map[string]any{"type": "image", "fileId": key}))
		}
	}
	body, err := yjs.EncodeStateAsUpdateV2(doc, nil)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
 ALTER TABLE entity DISABLE TRIGGER USER;
 ALTER TABLE document DISABLE TRIGGER USER;
 CREATE TEMP TABLE import_document_rewrites(document_id uuid PRIMARY KEY,snapshot bytea,assets jsonb,
  counts jsonb,refusal text,applied boolean NOT NULL DEFAULT false,source_table text DEFAULT 'whiteboard',
  owner_file_unavailable integer NOT NULL DEFAULT 0,unused_managed_locator integer NOT NULL DEFAULT 0) ON COMMIT DROP;
 CREATE TEMP TABLE import_decoded_file_uses(owner_id uuid,file_id uuid,PRIMARY KEY(owner_id,file_id)) ON COMMIT DROP;
 INSERT INTO entity(id,entity_type,parent_id,created_by,handle) VALUES
  ($1,'document',platform_id(),platform_id(),'fixture-board'),
  ($2,'document',platform_id(),platform_id(),'fixture-missing-body');
 INSERT INTO document(id,doc_type,role) VALUES($1,'excalidraw','standalone'),($2,'excalidraw','standalone');
 INSERT INTO import_document_rewrites(document_id,snapshot,assets,counts) VALUES
 ($1,$5,jsonb_build_array(jsonb_build_object('source_id',$3::uuid,'file_id',$3::uuid),
  jsonb_build_object('source_id',$4::uuid,'file_id',$4::uuid)),'{}'),
 ($2,$5,'[]','{}')`, pgx.QueryExecModeSimpleProtocol, board, missingBody, asset, missingAsset, body)
	require.NoError(t, err)
	store, err := openStorage(ctx, []app.FileStorageTarget{{Name: "fixture", Kind: "fs", Endpoint: t.TempDir()}})
	require.NoError(t, err)
	rows := []file{{ID: version}, {ID: copied, OwnerID: board, Bucket: entity.PlatformID}}
	refs := []reference{{Owner: board, Slot: "version", File: &version}}
	require.NoError(t, publishDocumentRewrites(ctx, tx, store, rows, refs, map[[2]uuid.UUID]int{{asset, board}: 1}, nil))
	snapshot, err := store.readPublishedBytes(ctx, rows[0].Hash)
	require.NoError(t, err)
	updated := yjs.NewDoc("published")
	t.Cleanup(updated.Destroy)
	require.NoError(t, yjs.ApplyUpdateV2(updated, snapshot, nil))
	require.Equal(t, map[string]any{"kept": "/api/files/" + copied.String()}, updated.GetMap("files").Entries())
	var available, unused, refused int
	require.NoError(t, tx.QueryRow(ctx, `SELECT sum(owner_file_unavailable),sum(unused_managed_locator),
 count(*) FILTER(WHERE refusal='unavailable_rewritten_snapshot_operand') FROM import_document_rewrites`).Scan(&available, &unused, &refused))
	require.Equal(t, []int{1, 1, 1}, []int{available, unused, refused})
}
