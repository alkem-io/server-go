package canonical_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/canonical"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/service"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type adapterFixture struct {
	pool    *pgxpool.Pool
	store   *postgres.Store
	files   *canonical.FileService
	ingest  *app.FileIngestService
	system  uuid.UUID
	bucket  uuid.UUID
	renames *app.FileRenameService
	events  *app.DocumentEventService
}

func newAdapter(t *testing.T) adapterFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := t.Context()
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	root := t.TempDir()
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('upload','fs',$1)`, root)
	require.NoError(t, err)
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	staging, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	cache, err := storage.NewCache(ctx, t.TempDir(), 1<<20, app.FileCachePolicy{MaxResidence: 3600e9, ReconcileInterval: 60e9}, store)
	require.NoError(t, err)
	targets := map[string]app.BlobStorage{"upload": target}
	ingest := &app.FileIngestService{Publisher: store, Buckets: store, Contents: store, Staging: staging, Targets: targets}
	download := &app.FileDownloadService{Repository: store, Cache: cache, Targets: targets}
	ctx = app.WithActor(ctx, app.ActorContext{Requester: system, Effective: system})
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	fixture := adapterFixture{pool: pool, store: store, system: system,
		files: canonical.New(pool, download, ingest, system, 1<<20), ingest: ingest,
		renames: &app.FileRenameService{Repository: store, Documents: store},
		events:  &app.DocumentEventService{Transactor: store, Documents: store}}
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket(platform_id())`).Scan(&fixture.bucket))
	return fixture
}

func (f adapterFixture) createOfficeFile(t *testing.T, data []byte) string {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.system, Effective: f.system})
	stage, err := f.ingest.StageTrustedFile(ctx, bytes.NewReader(data), "application/pdf", true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	file, err := f.store.CreateLegacyFile(ctx, postgres.LegacyCreateFile{Bucket: f.bucket, Creator: &f.system, Name: "fixture.pdf"}, stage)
	require.NoError(t, err)
	return file.ID.String()
}

func TestTheWOPIFileAdapterWorksOnTheCanonicalFiles(t *testing.T) {
	fixture := newAdapter(t)
	ctx, files, system := t.Context(), fixture.files, fixture.system

	rendered := []byte("%PDF-1.4\n% rendered " + uuid.NewString() + "\n%%EOF\n")
	preview := fixture.createOfficeFile(t, rendered)
	document, err := files.FindByID(ctx, preview)
	require.NoError(t, err)
	digest := sha256.Sum256(rendered)
	require.Equal(t, "fixture.pdf", document.DisplayName)
	require.Equal(t, hex.EncodeToString(digest[:]), document.ExternalID)
	require.Equal(t, system.String(), document.CreatedBy)
	read := func(id string) []byte {
		t.Helper()
		content, err := files.ReadFile(ctx, id)
		require.NoError(t, err)
		raw, err := io.ReadAll(content)
		require.NoError(t, err)
		return raw
	}
	require.Equal(t, rendered, read(preview))

	require.NoError(t, pgx.BeginFunc(ctx, fixture.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id,updated_at) VALUES(gen_random_uuid(),'office_text','`+preview+`',now()-interval '1 hour')`)
		return err
	}))
	opened, err := files.FindByID(ctx, preview)
	require.NoError(t, err)
	saved := []byte("%PDF-1.4\n% saved " + uuid.NewString() + "\n%%EOF\n")
	written, err := files.WriteFile(ctx, preview, bytes.NewReader(saved))
	require.NoError(t, err)
	savedDigest := sha256.Sum256(saved)
	require.Equal(t, hex.EncodeToString(savedDigest[:]), written.ExternalID)
	require.Equal(t, "application/pdf", written.MimeType)
	require.Equal(t, int64(len(saved)), written.Size)
	require.Equal(t, saved, read(preview), "the save replaced the bytes under the same id")
	after, err := files.FindByID(ctx, preview)
	require.NoError(t, err)
	require.True(t, after.UpdatedAt.After(opened.UpdatedAt), "a save into a fresh blob moves the source date")
	_, err = files.WriteFile(ctx, preview, bytes.NewReader(rendered))
	require.NoError(t, err)
	reused, err := files.FindByID(ctx, preview)
	require.NoError(t, err)
	require.True(t, reused.UpdatedAt.After(after.UpdatedAt), "a save into a blob published earlier moves the source date too")
	_, err = files.WriteFile(ctx, preview, bytes.NewReader([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")))
	require.ErrorIs(t, err, app.ErrFileMIME, "the stored type stays authoritative")

	_, err = files.ReadFile(ctx, uuid.NewString())
	require.ErrorIs(t, err, fs.ErrNotExist)

	unknown, err := files.FindByID(ctx, "not-a-uuid")
	require.NoError(t, err)
	require.Nil(t, unknown)
	_, err = files.WriteFile(ctx, "not-a-uuid", bytes.NewReader(saved))
	require.Error(t, err)
	_, err = files.ReadFile(ctx, "not-a-uuid")
	require.Error(t, err)
}

// TestAnEditorRenameNamesTheDocumentAndItsFile: the rename event is applied in the same binary, as legacy's server consumer
// did: the document's display name and the file's name with its type's extension; the window events have no consumer.
func TestAnEditorRenameNamesTheDocumentAndItsFile(t *testing.T) {
	fixture := newAdapter(t)
	ctx := t.Context()
	pdf := []byte("%PDF-1.4\n% office " + uuid.NewString() + "\n%%EOF\n")
	file := fixture.createOfficeFile(t, pdf)
	document := uuid.New()
	require.NoError(t, pgx.BeginFunc(ctx, fixture.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id) VALUES('`+document.String()+`','office_text','`+file+`');
 INSERT INTO profile(entity_id,entity_type,display_name) VALUES('`+document.String()+`','document','Before')`)
		return err
	}))
	publisher := canonical.NewPublisher(fixture.files, fixture.renames, fixture.events)
	type event struct {
		DocumentID  string `json:"documentId"`
		DisplayName string `json:"displayName"`
	}
	require.NoError(t, publisher.Publish(ctx, service.RenameTopic, event{DocumentID: file, DisplayName: "Quarterly plan"}))
	var title, name string
	require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT p.display_name,f.name FROM profile p JOIN document d ON d.id=p.entity_id
 JOIN file f ON f.id=d.content_file_id WHERE d.id=$1`, document).Scan(&title, &name))
	require.Equal(t, []string{"Quarterly plan", "Quarterly plan.pdf"}, []string{title, name})

	editor := uuid.New()
	window := struct {
		DocumentID     string   `json:"documentId"`
		WriteActors    []string `json:"writeActors"`
		ReadonlyActors []string `json:"readonlyActors"`
	}{file, []string{editor.String()}, []string{uuid.Nil.String()}}
	require.NoError(t, publisher.Publish(ctx, service.ContributionTopic, window))
	window.WriteActors = []string{}
	require.NoError(t, publisher.Publish(ctx, service.ViewTopic, window))
	rows, err := fixture.pool.Query(ctx, `SELECT kind,aggregate_id,payload->'write_actors',payload->'refs' FROM outbox WHERE aggregate_id=$1 ORDER BY id`, document)
	require.NoError(t, err)
	type recorded struct {
		kind      string
		aggregate uuid.UUID
		writers   []uuid.UUID
		refs      map[string][]uuid.UUID
	}
	facts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (recorded, error) {
		var r recorded
		return r, row.Scan(&r.kind, &r.aggregate, &r.writers, &r.refs)
	})
	require.NoError(t, err)
	require.Equal(t, []recorded{
		{"entity.changed.v1", document, nil, map[string][]uuid.UUID{"subjects": {document}}},
		{"document.edited.v1", document, []uuid.UUID{editor}, map[string][]uuid.UUID{"actors": {editor}, "subjects": {document}}},
		{"document.viewed.v1", document, []uuid.UUID{}, map[string][]uuid.UUID{"actors": {}, "subjects": {document}}},
	}, facts, "the rename and editor windows record facts on the document, with the anonymous viewer omitted")
	require.Error(t, publisher.Publish(ctx, "collaboration-office-document-unknown", window), "an unknown topic")
	require.Error(t, publisher.Publish(ctx, service.ViewTopic, event{DocumentID: "not-a-uuid"}))
	require.ErrorIs(t, publisher.Publish(ctx, service.RenameTopic, event{DocumentID: file, DisplayName: "  "}), domain.ErrInvalid,
		"a blank name never renames")
	require.Error(t, publisher.Publish(ctx, service.RenameTopic, event{DocumentID: uuid.NewString(), DisplayName: "x"}), "unknown file")
	require.Error(t, publisher.Publish(ctx, service.RenameTopic, event{DocumentID: "not-a-uuid", DisplayName: "x"}))
	require.Error(t, publisher.Publish(ctx, service.RenameTopic, func() {}), "an unencodable event")
	require.NoError(t, publisher.Close())
}
