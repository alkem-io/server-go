package postgres_test

import (
	"context"
	"crypto/sha256"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestReplaceFileContentRepointsTheFileInPlace: a WOPI save keeps the file's id and format, re-points it to the new blob, bumps
// its document's content version, renews it when it is a draft and retains the previous blob. A stale replacement fails with a conflict.
func TestReplaceFileContentRepointsTheFileInPlace(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	owner := publicationUsers(t, pool, 1)[0]
	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('rp','fs','/rp')`)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	accept := func(context.Context, string, string) error { return nil }
	original := []byte("original " + uuid.NewString())
	target, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	originalPublication := publicationOf(owner, owner, original, "doc.pdf")
	uploaded, err := store.PublishFile(ctx, originalPublication, func(ctx context.Context, _, name string) error {
		stage, err := target.Stage(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, stage.Discard()) }()
		_, err = stage.Write(original)
		require.NoError(t, err)
		return target.Put(ctx, name, stage)
	})
	require.NoError(t, err)
	document := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES('`+document.String()+`','document',platform_id(),'`+owner.String()+`');
 INSERT INTO document(id,doc_type,content_file_id) VALUES('`+document.String()+`','office_text','`+uploaded.ID.String()+`')`)
		return err
	}))
	current, err := store.ReplaceableFile(ctx, uploaded.ID)
	require.NoError(t, err)
	require.Equal(t, app.ReplaceableFile{MIME: "application/pdf", Hash: sha256.Sum256(original), MaxSize: current.MaxSize}, current)
	require.Positive(t, current.MaxSize)

	saver := &owner
	replace := func(file uuid.UUID, previous [32]byte, content []byte) (app.UploadedFile, error) {
		return store.ReplaceFileContent(ctx, app.FileReplacement{File: file, Saver: saver, Previous: previous,
			Blob: app.Blob{Name: postgres.BlobNameForTest(string(content)), Hash: sha256.Sum256(content), Size: int64(len(content))},
			MIME: "application/pdf", Metadata: []byte(`{"format":"changed","format_version":9,"pages":3}`), StagedAt: time.Now()}, accept)
	}
	saved := []byte("saved " + uuid.NewString())
	result, err := replace(uploaded.ID, current.Hash, saved)
	require.NoError(t, err)
	require.Equal(t, app.UploadedFile{ID: uploaded.ID, Hash: sha256.Sum256(saved), Size: int64(len(saved)), MIME: "application/pdf"}, result)
	var facts int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='entity.changed.v1'
 AND aggregate_id=$1 AND payload->'refs'->'subjects'=$2::jsonb`, document, `["`+document.String()+`"]`).Scan(&facts))
	require.Equal(t, 1, facts, "successful Office replace enqueues the current document exactly once")
	var (
		hash     []byte
		size     int64
		format   string
		version  string
		pages    string
		revision int64
		retained bool
		present  string
	)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT f.content_hash,f.size,f.content_metadata->>'format',f.content_metadata->>'format_version',
 f.content_metadata->>'pages',d.content_version,(SELECT state='present' FROM blob_replica WHERE content_hash=$2 AND target='rp'),
 (SELECT state FROM blob_replica WHERE content_hash=f.content_hash AND target='rp')
 FROM file f JOIN document d ON d.content_file_id=f.id WHERE f.id=$1`, uploaded.ID, current.Hash[:]).
		Scan(&hash, &size, &format, &version, &pages, &revision, &retained, &present))
	digest := sha256.Sum256(saved)
	require.Equal(t, digest[:], hash)
	require.Equal(t, int64(len(saved)), size)
	require.Equal(t, []string{"application/pdf", "1", "3"}, []string{format, version, pages}, "the format stays; extracted metadata is replaced")
	require.Equal(t, int64(1), revision, "the document's content version is bumped")
	require.True(t, retained, "the old replica stays present after the last file row moves off it")
	oldReader, err := target.Open(ctx, originalPublication.Blob.Name)
	require.NoError(t, err)
	oldBytes, err := io.ReadAll(oldReader)
	require.NoError(t, err)
	require.NoError(t, oldReader.Close())
	require.Equal(t, original, oldBytes)
	require.Equal(t, "present", present)

	for _, raw := range []string{`{"broken"`, `null`} {
		proposed := []byte("unpublishable replacement " + uuid.NewString())
		proposedHash := sha256.Sum256(proposed)
		_, err := store.ReplaceFileContent(ctx, app.FileReplacement{
			File: uploaded.ID, Previous: digest, MIME: "application/pdf", Metadata: []byte(raw), StagedAt: time.Now(),
			Blob: app.Blob{Name: postgres.BlobNameForTest(string(proposed)), Hash: proposedHash, Size: int64(len(proposed))},
		}, accept)
		require.Error(t, err)
		var durable bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT committed FROM blob WHERE content_hash=$1`, proposedHash[:]).Scan(&durable))
		require.False(t, durable, "metadata refusal rolls back the commit marker")
		actual, err := store.ReplaceableFile(ctx, uploaded.ID)
		require.NoError(t, err)
		require.Equal(t, digest, actual.Hash, "the previous bytes remain current")
	}

	_, err = replace(uploaded.ID, current.Hash, []byte("stale "+uuid.NewString()))
	require.ErrorIs(t, err, domain.ErrConflict, "the file no longer holds the content this replace read")

	var draft bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT draft_expires_at IS NULL FROM document WHERE id=$1`, document).Scan(&draft))
	require.True(t, draft, "a document that is no draft stays one")
	_, err = pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()+interval '1 hour' WHERE id=$1`, document)
	require.NoError(t, err)
	_, err = store.PublishFile(ctx, publicationOf(owner, owner, saved, "copy.pdf"), accept)
	require.NoError(t, err)
	other := uuid.New()
	saver = &other
	another := []byte("another saver " + uuid.NewString())
	_, err = replace(uploaded.ID, digest, another)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT draft_expires_at < now()+interval '2 hours' FROM document WHERE id=$1`, document).Scan(&draft))
	require.True(t, draft, "a save by someone other than the draft's creator keeps its expiry")
	saver = &owner
	_, err = replace(uploaded.ID, sha256.Sum256(another), []byte("again "+uuid.NewString()))
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT draft_expires_at BETWEEN now()+interval '7 days'-interval '1 minute'
 AND now()+interval '7 days' FROM document WHERE id=$1`, document).Scan(&draft))
	require.True(t, draft, "a saved draft lives documents/draft_ttl (P7D) from the save")
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state='present' FROM blob_replica WHERE content_hash=$1 AND target='rp'`, digest[:]).Scan(&retained))
	require.True(t, retained, "the replica for a shared blob stays present")

	_, err = pool.Exec(t.Context(), `UPDATE document SET content_file_id=NULL WHERE id=$1`, document)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `DELETE FROM file WHERE id=$1`, uploaded.ID)
	require.NoError(t, err)
	_, err = store.ReplaceableFile(ctx, uploaded.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = replace(uploaded.ID, digest, []byte("late write "+uuid.NewString()))
	require.ErrorIs(t, err, domain.ErrConflict, "a save that already staged bytes cannot recreate a concurrently deleted file")
}

// TestRenameContentDocumentNamesTheOneDocumentAndItsFile: both names change together, only for the one document whose content
// the file is.
func TestRenameContentDocumentNamesTheOneDocumentAndItsFile(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry) // the rename enqueues its fact
	owner := publicationUsers(t, pool, 1)[0]
	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('rn','fs','/rn')`)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	accept := func(context.Context, string, string) error { return nil }
	upload := func() uuid.UUID {
		file, err := store.PublishFile(ctx, publicationOf(owner, owner, []byte("rename "+uuid.NewString()), "old.pdf"), accept)
		require.NoError(t, err)
		return file.ID
	}
	documentOf := func(file uuid.UUID) uuid.UUID {
		document := uuid.New()
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id) VALUES('`+document.String()+`','office_text','`+file.String()+`');
 INSERT INTO profile(entity_id,entity_type,display_name) VALUES('`+document.String()+`','document','Old')`)
			return err
		}))
		return document
	}
	names := func(document, file uuid.UUID) []string {
		var title, name string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT display_name FROM profile WHERE entity_id=$1),(SELECT name FROM file WHERE id=$2)`,
			document, file).Scan(&title, &name))
		return []string{title, name}
	}
	single := upload()
	document := documentOf(single)
	renamed, err := store.RenameContentDocument(ctx, single, "New", "New.pdf")
	require.NoError(t, err)
	require.True(t, renamed)
	require.Equal(t, []string{"New", "New.pdf"}, names(document, single))

	loose := upload()
	renamed, err = store.RenameContentDocument(ctx, loose, "New", "New.pdf")
	require.NoError(t, err)
	require.False(t, renamed, "a file that is no document's content")
	shared := upload()
	first := documentOf(shared)
	documentOf(shared)
	renamed, err = store.RenameContentDocument(ctx, shared, "New", "New.pdf")
	require.NoError(t, err)
	require.False(t, renamed, "two documents claim the file")
	require.Equal(t, []string{"Old", "old.pdf"}, names(first, shared))

	content, err := store.ContentDocumentOf(ctx, single)
	require.NoError(t, err)
	require.Equal(t, document, content)
	for _, file := range []uuid.UUID{loose, shared} {
		_, err := store.ContentDocumentOf(ctx, file)
		require.ErrorIs(t, err, domain.ErrNotFound, "none or several content documents")
	}
}

func TestOfficePreviewPublicationLeavesTheLastPreviewOnRefusal(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	owner := publicationUsers(t, pool, 1)[0]
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('preview','fs','/preview')`)
	require.NoError(t, err)
	var doc uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Preview refusal',NULL,NULL,$1,'office_text'),'office_text','standalone'
 RETURNING id`, owner).Scan(&doc))
	staged := func(body string) app.TrustedFileStage {
		return app.TrustedFileStage{Blob: app.Blob{Name: postgres.BlobNameForTest(body), Hash: sha256.Sum256([]byte(body)), Size: int64(len(body))},
			MIME: "image/png", Metadata: []byte(`{"format":"image/png","format_version":1}`), StagedAt: time.Now(),
			Put: func(context.Context, string, string) error { return nil }}
	}
	source := staged("source " + uuid.NewString())
	source.MIME = "application/rtf"
	source.Metadata = []byte(`{"format":"application/rtf","format_version":1}`)
	file, err := store.CreateLegacyFile(ctx, postgres.LegacyCreateFile{Bucket: doc, Creator: &owner, Name: "source.rtf"}, source)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, doc, file.ID)
	require.NoError(t, err)
	target, err := store.OfficePreviewTarget(ctx, doc, uuid.Nil)
	require.NoError(t, err)
	quota := func(limit *int64) {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, doc, limit)
		require.NoError(t, err)
	}
	current := func() (id *uuid.UUID, hash []byte) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.preview_file_id,p.content_hash FROM document d
 LEFT JOIN file p ON p.id=d.preview_file_id WHERE d.id=$1`, doc).Scan(&id, &hash))
		return id, hash
	}
	offline := staged("offline " + uuid.NewString())
	offline.Put = func(context.Context, string, string) error { return io.ErrUnexpectedEOF }
	require.ErrorIs(t, store.PublishOfficePreview(ctx, target, offline, owner), io.ErrUnexpectedEOF)

	initial := staged("initial preview " + uuid.NewString())
	expiredInitial := staged("expired initial preview " + uuid.NewString())
	expiredInitial.StagedAt = time.Now().Add(-48 * time.Hour)
	require.ErrorIs(t, store.PublishOfficePreview(ctx, target, expiredInitial, owner), app.ErrStageDeadline)
	quota(&source.Blob.Size)
	require.ErrorIs(t, store.PublishOfficePreview(ctx, target, initial, owner), app.ErrFileQuota)
	id, _ := current()
	require.Nil(t, id)
	quota(nil)
	require.NoError(t, store.PublishOfficePreview(ctx, target, initial, owner))
	id, hash := current()
	require.NotNil(t, id)
	require.Equal(t, initial.Blob.Hash[:], hash)

	require.ErrorIs(t, store.PublishOfficePreview(ctx, target, staged("stale "+uuid.NewString()), owner), domain.ErrConflict)
	refresh, err := store.OfficePreviewTarget(ctx, doc, uuid.Nil)
	require.NoError(t, err)
	late := staged("expired " + uuid.NewString())
	late.StagedAt = time.Now().Add(-48 * time.Hour)
	require.ErrorIs(t, store.PublishOfficePreview(ctx, refresh, late, owner), app.ErrStageDeadline)
	appliedQuota := source.Blob.Size + initial.Blob.Size
	quota(&appliedQuota)
	grown := staged("larger preview for the same file " + uuid.NewString())
	require.ErrorIs(t, store.PublishOfficePreview(ctx, refresh, grown, owner), app.ErrFileQuota)
	after, hash := current()
	require.Equal(t, id, after)
	require.Equal(t, initial.Blob.Hash[:], hash)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE bucket_id=$1`, doc).Scan(&count))
	require.Equal(t, 2, count, "failed and stale renders cannot add preview rows")

	// A content save that commits while the preview write waits on the document row discards the render of the old bytes.
	quota(nil)
	pending, err := store.OfficePreviewTarget(ctx, doc, uuid.Nil)
	require.NoError(t, err)
	saved := staged("saved content " + uuid.NewString())
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($2,$3,$4,true) RETURNING content_hash)
 UPDATE file SET content_hash=(SELECT content_hash FROM b) WHERE id=$1`, file.ID, saved.Blob.Hash[:], saved.Blob.Name, saved.Blob.Size)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE document SET content_version=content_version+1,updated_at=now() WHERE id=$1`, doc)
	require.NoError(t, err)
	published := make(chan error, 1)
	go func() {
		published <- store.PublishOfficePreview(ctx, pending, staged("render of the old content "+uuid.NewString()), owner)
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
 WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%name: SetOfficePreview%')`).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, tx.Commit(ctx))
	require.ErrorIs(t, <-published, domain.ErrConflict)
}
