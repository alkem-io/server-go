package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
)

// ingestingFileContainer accepts the trusted multipart create and verifies that preview requests only name committed documents.
type ingestingFileContainer struct {
	ingest        atomic.Pointer[app.FileIngestService]
	download      atomic.Pointer[app.FileDownloadService]
	store         atomic.Pointer[postgres.Store]
	system        atomic.Pointer[uuid.UUID]
	refuse        atomic.Int32
	previews      atomic.Int32
	refusePreview atomic.Bool
	blobReads     atomic.Int32
	creates       atomic.Int32
	outsideTx     atomic.Pointer[pgxpool.Pool]
	beforeCreate  atomic.Pointer[func()]
	refuseBlob    atomic.Bool
}

// awaitPreviews waits until the container has been asked for want previews: the offer after a commit runs off the request.
func (c *ingestingFileContainer) awaitPreviews(t *testing.T, want int32, message string) {
	t.Helper()
	require.Eventually(t, func() bool { return c.previews.Load() == want }, 10*time.Second, 10*time.Millisecond, message)
}

func (c *ingestingFileContainer) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor, "core speaks h2c to the file container")
		assert.Empty(t, r.Header.Get("Authorization"))
		if path, ok := strings.CutPrefix(r.URL.Path, "/internal/blob/"); ok {
			c.checkOutsideTx(t)
			c.serveBlob(t, w, r, path)
			return
		}
		if document, ok := strings.CutPrefix(r.URL.Path, "/internal/wopi/documents/"); ok {
			id, err := uuid.Parse(strings.TrimSuffix(document, "/refresh-preview"))
			require.NoError(t, err)
			assert.Equal(t, http.MethodPost, r.Method)
			system := *c.system.Load()
			ctx := app.WithActor(r.Context(), app.ActorContext{Requester: system, Effective: system})
			target, err := c.store.Load().OfficePreviewTarget(ctx, id, uuid.Nil)
			require.NoError(t, err, "the preview can already read the committed content")
			require.Equal(t, id, target.Document)
			require.NotEqual(t, uuid.Nil, target.Content)
			c.previews.Add(1)
			if c.refusePreview.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		assert.Equal(t, "POST /internal/file", r.Method+" "+r.URL.Path)
		c.checkOutsideTx(t)
		c.creates.Add(1)
		if before := c.beforeCreate.Load(); before != nil {
			(*before)()
		}
		if status := c.refuse.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		parts, err := r.MultipartReader()
		require.NoError(t, err)
		fields := map[string]string{}
		var stage app.TrustedFileStage
		for {
			part, err := parts.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			if part.FormName() == "file" {
				stage, err = c.ingest.Load().StageTrustedFile(r.Context(), part, part.Header.Get("Content-Type"), false)
				require.NoError(t, err)
				defer func() { require.NoError(t, stage.Discard()) }()
			} else {
				value, err := io.ReadAll(part)
				require.NoError(t, err)
				fields[part.FormName()] = string(value)
			}
		}
		require.NotNil(t, stage.Put)
		require.NotContains(t, fields, "skipDedup")
		require.NotContains(t, fields, "operation")
		bucket, err := uuid.Parse(fields["storageBucketId"])
		require.NoError(t, err)
		creator, err := uuid.Parse(fields["createdBy"])
		require.NoError(t, err)
		system := *c.system.Load()
		file, err := c.store.Load().CreateLegacyFile(app.WithActor(r.Context(), app.ActorContext{Requester: system, Effective: system}),
			postgres.LegacyCreateFile{Bucket: bucket, Creator: &creator, Name: fields["displayName"], Temporary: fields["temporaryLocation"] == "true"}, stage)
		if err != nil {
			t.Logf("ingest refused: %v", err)
			httpadapter.WriteFileError(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]uuid.UUID{"id": file.ID})
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func (c *ingestingFileContainer) checkOutsideTx(t *testing.T) {
	t.Helper()
	if pool := c.outsideTx.Load(); pool != nil {
		assert.Zero(t, pool.Stat().AcquiredConns(), "snapshot File I/O must run outside the post transaction")
	}
}

func (c *ingestingFileContainer) serveBlob(t *testing.T, w http.ResponseWriter, r *http.Request, path string) {
	t.Helper()
	if c.refuseBlob.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	require.Equal(t, http.MethodGet, r.Method)
	name, ok := strings.CutSuffix(path, "/content")
	require.True(t, ok)
	var hash [sha256.Size]byte
	n, err := hex.Decode(hash[:], []byte(name))
	require.NoError(t, err)
	require.Equal(t, len(hash), n)
	file, err := c.store.Load().LegacyBlobByHash(r.Context(), hash)
	if err != nil {
		httpadapter.WriteFileError(w, err)
		return
	}
	_, reader, err := c.download.Load().OpenInternalBlob(r.Context(), file, "")
	if err != nil {
		httpadapter.WriteFileError(w, err)
		return
	}
	defer func() { require.NoError(t, reader.Close()) }()
	c.blobReads.Add(1)
	_, err = io.Copy(w, reader)
	require.NoError(t, err)
}

func (c *ingestingFileContainer) bind(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	root := t.TempDir()
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('core-blank','fs',$1)`, root)
	require.NoError(t, err)
	staging, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	var credentials int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1`, system).Scan(&credentials))
	require.Zero(t, credentials, "Office initialization starts with a credential-free system actor")
	c.system.Store(&system)
	c.store.Store(store)
	targets := map[string]app.BlobStorage{"core-blank": target}
	c.ingest.Store(&app.FileIngestService{Publisher: store, Buckets: store, Staging: staging, Targets: targets})
	cache, err := storage.NewCache(t.Context(), t.TempDir(), 1<<20, app.FileCachePolicy{}, store)
	require.NoError(t, err)
	c.download.Store(&app.FileDownloadService{Repository: store, Cache: cache, Targets: targets})
}

func (f *documentFixture) createDocument(t *testing.T, actor uuid.UUID, input map[string]any) (uuid.UUID, []string) {
	t.Helper()
	var data struct {
		CreateDocument *struct {
			Node *struct{ ID uuid.UUID }
		}
	}
	codes := f.call(t, actor, `mutation($input:CreateDocumentInput!){createDocument(input:$input){node{id} omissions{path}}}`,
		map[string]any{"input": input}, &data)
	if data.CreateDocument == nil || data.CreateDocument.Node == nil {
		return uuid.Nil, codes
	}
	return data.CreateDocument.Node.ID, codes
}

// officeContent is a document's content file as createDocument left it.
type officeContent struct {
	File, Bucket, Author uuid.UUID
	DocType, MIME, Name  string
	Size, Version        int64
	Attached, Referenced bool
}

func (f *documentFixture) officeContent(t *testing.T, document uuid.UUID) officeContent {
	t.Helper()
	var c officeContent
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.id,f.bucket_id,f.created_by,d.doc_type::text,f.mime,f.name,f.size,d.content_version,
 f.attachment_state='attached',f.owner_entity_id IS NOT DISTINCT FROM d.id
 FROM document d JOIN file f ON f.id=d.content_file_id WHERE d.id=$1`, document).
		Scan(&c.File, &c.Bucket, &c.Author, &c.DocType, &c.MIME, &c.Name, &c.Size, &c.Version, &c.Attached, &c.Referenced))
	return c
}

func officeFlag(t *testing.T, f *documentFixture) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-office-documents' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "office-"+uuid.NewString(), f.space)
	require.NoError(t, err)
}

// TestCreateDocumentMakesABlankOfficeDocument drives createDocument for a blank office document over core's served GraphQL
// handler with core's composition, as legacy createCollaboraDocument's blank mode (collabora.document.service.ts:56-160): the
// file container ingests the type's canonical zero bytes named displayName plus its extension into the parent's bucket, and the
// document's content is the creator's own copy in the document's bucket, attached with its file reference; two blanks never
// share a row; a PDF is import-only; a refused ingest creates nothing; a failed transaction leaves only the never-attached
// ingest, for the 24-hour removal.
func TestCreateDocumentMakesABlankOfficeDocument(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	container := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	f := newDocumentFixture(t)
	container.bind(t, f.pool)
	officeFlag(t, f)
	sheet := "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

	budget := map[string]any{"parent": f.space, "displayName": "Budget", "docType": "OFFICE_SHEET"}
	_, codes := f.createDocument(t, f.outsider, budget)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	_, codes = f.createDocument(t, f.member, budget)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Scan", "docType": "PDF"})
	require.Equal(t, []string{"VALIDATION"}, codes, "a PDF is import-only")

	// This isolated fixture removes upload grants while preserving the document creation grants.
	_, err := f.pool.Exec(t.Context(), `DELETE FROM implication WHERE output='FILE_UPLOAD'; DELETE FROM grant_rule WHERE privilege='FILE_UPLOAD'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.serving.Reset()
	policy, err := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy()).UploadAuthorization(app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin}), f.space, "FILE_UPLOAD", false)
	require.NoError(t, err)
	require.True(t, policy.Readable)
	require.False(t, policy.Writable, "the document creator holds no FILE_UPLOAD")

	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	_, codes = f.createDocument(t, f.admin, budget)
	require.Equal(t, []string{"VALIDATION"}, codes, "the File HTTP quota refusal reaches Core even for a zero-byte blank")
	var refusedFiles int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1 AND name='Budget.xlsx'`, f.space).Scan(&refusedFiles))
	require.Zero(t, refusedFiles)
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, f.space)
	require.NoError(t, err)

	id, codes := f.createDocument(t, f.admin, budget)
	require.Empty(t, codes)
	content := f.officeContent(t, id)
	require.Equal(t, officeContent{File: content.File, Bucket: id, Author: f.admin, DocType: "office_sheet", MIME: sheet, Name: "Budget.xlsx",
		Attached: true, Referenced: true}, content, "the content is the creator's own zero bytes in the document's bucket")
	var ingested int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file o JOIN file c ON c.id=$1
 WHERE o.bucket_id=$2 AND o.content_hash=c.content_hash AND o.name='Budget.xlsx' AND o.size=0 AND o.attachment_state='never'`,
		content.File, f.space).Scan(&ingested))
	require.Equal(t, 1, ingested, "the ingest itself stays never attached in the parent's bucket")

	container.refusePreview.Store(true)
	again, codes := f.createDocument(t, f.admin, budget)
	container.awaitPreviews(t, 2, "the refused preview was offered")
	container.refusePreview.Store(false)
	require.Empty(t, codes, "an unavailable preview queue cannot roll back blank document creation")
	require.NotEqual(t, content.File, f.officeContent(t, again).File, "every blank owns its row (legacy skipDedup)")
	drawing, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Plan", "docType": "OFFICE_DRAWING"})
	require.Empty(t, codes)
	require.Equal(t, []string{"application/vnd.oasis.opendocument.graphics", "Plan.odg"},
		[]string{f.officeContent(t, drawing).MIME, f.officeContent(t, drawing).Name})

	container.refuse.Store(http.StatusForbidden)
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Refused", "docType": "OFFICE_TEXT"})
	require.Equal(t, []string{"FORBIDDEN"}, codes, "the file container's refusal keeps its meaning")
	container.refuse.Store(0)

	var documents int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM profile WHERE display_name='Refused'`).Scan(&documents))
	require.Zero(t, documents)
	container.awaitPreviews(t, 3, "only committed blank documents schedule an Office preview")
}

func TestCreateBlankOfficeUnderExistingPostUsesPostBucket(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	container := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	f := newDocumentFixture(t)
	container.bind(t, f.pool)
	officeFlag(t, f)

	post := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["office_text"]}`)
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	id, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": post, "displayName": "Post notes", "docType": "OFFICE_TEXT", "role": "CONTENT",
	})
	require.Empty(t, codes)
	require.Equal(t, id, f.officeContent(t, id).Bucket)
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT bucket_id FROM file WHERE name='Post notes.docx'
 AND attachment_state='never'`).Scan(&bucket))
	require.Equal(t, post, bucket)
}

// uploaded is a committed upload into bucket by creator, never attached, as the browser upload leaves one.
func (f *documentFixture) uploaded(t *testing.T, bucket, creator uuid.UUID, mime, name string) uuid.UUID {
	t.Helper()
	id, hash := uuid.New(), sha256.Sum256([]byte("upload "+uuid.NewString()))
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed)
 VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),3,true)`, hash[:]); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,$2,$3,$4,3,$5,jsonb_build_object('format',$4::text,'format_version',1),$6)`, id, bucket, hash[:], mime, name, creator)
		return err
	}))
	return id
}

// sameBytes says the document's content file is a new row on the bytes of source.
func (f *documentFixture) sameBytes(t *testing.T, document, source uuid.UUID) bool {
	t.Helper()
	var same bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id<>s.id AND c.content_hash=s.content_hash
 FROM document d JOIN file c ON c.id=d.content_file_id JOIN file s ON s.id=$2 WHERE d.id=$1`, document, source).Scan(&same))
	return same
}

func (f *documentFixture) displayName(t *testing.T, document uuid.UUID) string {
	t.Helper()
	var name string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=$1`, document).Scan(&name))
	return name
}

// TestCreateDocumentFromAnUploadASourceOrABlueprint drives createDocument's content-file cases over core's served GraphQL
// handler, as legacy createCollaboraDocument's upload and source-copy modes: the content is always the document's own new row
// on the given bytes (skipDedup), attached with its file reference. An upload must be the actor's own never-attached file
// in the parent's bucket of a supported office type, which gives the type, and its file name the default name; a source needs
// READ and gives its type and name; a blueprint's document follows the source rules, its bound file matching its digest, or is
// declared blank; a whiteboard from content needs the collaboration room; at most one content case is given.
func TestCreateDocumentFromAnUploadASourceOrABlueprint(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	const publicOrigin = "https://files.example.test"
	t.Setenv("PUBLIC_BASE_URL", publicOrigin)
	container := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	f := newDocumentFixture(t)
	container.bind(t, f.pool)
	officeFlag(t, f)
	docx := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

	numbers := f.uploaded(t, f.space, f.admin, "text/csv", "Q3 numbers.csv")
	for _, refused := range []map[string]any{
		{"parent": f.space, "docType": "OFFICE_TEXT", "file": f.uploaded(t, f.space, f.member, docx, "theirs.docx")},
		{"parent": f.space, "docType": "OFFICE_TEXT", "file": f.uploaded(t, f.officePost, f.admin, docx, "elsewhere.docx")},
		{"parent": f.space, "docType": "OFFICE_TEXT", "file": f.uploaded(t, f.space, f.admin, "image/png", "photo.png")},
		{"parent": f.space, "docType": "OFFICE_TEXT", "file": uuid.New()},
		{"parent": f.space, "docType": "OFFICE_TEXT", "file": numbers, "sourceDocument": f.office},
	} {
		_, codes := f.createDocument(t, f.admin, refused)
		require.Equal(t, []string{"VALIDATION"}, codes, "%v", refused)
	}
	// Only this disposable fixture gives the not-yet-created document bucket a finite quota.
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 2`)
	require.NoError(t, err)
	_, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "file": numbers, "displayName": "Quota refused"})
	require.Equal(t, []string{"VALIDATION"}, codes)
	var documents, copies int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM profile WHERE display_name='Quota refused'),
 (SELECT count(*) FROM file WHERE id<>$1 AND content_hash=(SELECT content_hash FROM file WHERE id=$1))`, numbers).Scan(&documents, &copies))
	require.Zero(t, documents, "the refused copy rolls back its owner creation")
	require.Zero(t, copies, "the refused copy leaves no row")
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 3`)
	require.NoError(t, err)
	imported, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "file": numbers})
	require.Empty(t, codes)
	content := f.officeContent(t, imported)
	require.Equal(t, []any{"office_sheet", "text/csv", imported, f.admin, true, true}, []any{content.DocType, content.MIME, content.Bucket,
		content.Author, content.Attached, content.Referenced}, "the upload's type makes the document a spreadsheet")
	require.True(t, f.sameBytes(t, imported, numbers))
	require.Equal(t, "Q3 numbers", f.displayName(t, imported), "the name defaults from the file name without its extension")
	container.awaitPreviews(t, 1, "the creation copy schedules a render when committed")
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes DROP DEFAULT`)
	require.NoError(t, err)
	named, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Budget", "docType": "OFFICE_SHEET",
		"file": f.uploaded(t, f.space, f.admin, "text/csv", "b.csv")})
	require.Empty(t, codes)
	require.Equal(t, "Budget", f.displayName(t, named))
	attached := f.uploaded(t, f.space, f.admin, "text/csv", "attached.csv")
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `UPDATE file SET attachment_state='attached' WHERE id=$1`, attached); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.space, attached)
		return err
	}))
	fromGrant, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_SHEET", "file": attached})
	require.Empty(t, codes)
	require.True(t, f.sameBytes(t, fromGrant, attached), "creating a document copies a file that the upload grant attached to the parent")

	var documentOptions []byte
	var documentMIME []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT options,default_allowed_mime FROM entity_type_config WHERE entity_type='document'`).
		Scan(&documentOptions, &documentMIME))
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_type_config SET
 options=jsonb_set(options,'{storage,default_bucket,max_file_size}','2'::jsonb), default_allowed_mime='{application/pdf}'
 WHERE entity_type='document'`)
	require.NoError(t, err)
	overUploadLimit, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_SHEET", "file": numbers})
	require.Empty(t, codes, "the Office copy ignores the destination's upload size and MIME limits")
	require.True(t, f.sameBytes(t, overUploadLimit, numbers))
	require.EqualValues(t, 3, f.officeContent(t, overUploadLimit).Size)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_type_config SET options=$1,default_allowed_mime=$2 WHERE entity_type='document'`,
		documentOptions, documentMIME)
	require.NoError(t, err)

	var public uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&public))
	_, codes = f.createDocument(t, f.outsider, map[string]any{"parent": public, "docType": "OFFICE_TEXT", "sourceDocument": f.office})
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a source needs READ")
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_SHEET", "sourceDocument": f.empty})
	require.Equal(t, []string{"VALIDATION"}, codes, "a source without content")
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "sourceDocument": uuid.New()})
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	_, err = f.pool.Exec(t.Context(), `UPDATE file SET created_by=$1,owner_entity_id=$3 WHERE id=$2`, f.member, f.content, f.office)
	require.NoError(t, err)
	copied, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Ignored", "docType": "OFFICE_SHEET",
		"sourceDocument": f.office})
	require.Empty(t, codes)
	content = f.officeContent(t, copied)
	require.Equal(t, []any{"office_text", docx, "plan.docx", copied, true}, []any{content.DocType, content.MIME, content.Name, content.Bucket,
		content.Referenced}, "type and bytes come from the source")
	require.True(t, f.sameBytes(t, copied, f.content), "the copy is the new document's own row")
	require.Equal(t, f.admin, content.Author, "the reader who created the copy owns its attribution")
	require.Equal(t, f.member, f.officeContent(t, f.office).Author, "the source retains its creator")
	require.Equal(t, "Plan", f.displayName(t, copied), "the name comes from the source")

	var digest string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, f.content).Scan(&digest))
	blueprint := func(docType string, content *bool, asset, file string) map[string]any {
		engine := "wopi"
		if docType == "excalidraw" {
			engine = "yjs"
		}
		node := map[string]any{"key": "doc", "parent": nil, "type": "document", "profile": map[string]any{"display_name": "From template"},
			"data": map[string]any{"doc_type": docType, "engine": engine}, "attributes": []any{}}
		if content != nil {
			node["data"].(map[string]any)["has_content"] = *content
		}
		artifacts := map[string]any{}
		assets := map[string]any{}
		bindings := map[string]string{}
		if asset != "" {
			artifacts["doc"] = map[string]any{"asset": asset, "engine": engine, "format": docx, "format_version": 1, "assets": []any{}}
			assets[asset] = map[string]any{"digest": asset, "size": 1}
			bindings[asset] = "/api/files/" + file
		}
		return map[string]any{"v": 1, "root": "doc", "nodes": []any{node}, "choiceSets": []any{}, "labels": []any{},
			"references": []any{}, "links": []any{}, "defaults": []any{}, "files": []any{}, "artifacts": artifacts, "assets": assets,
			"bindings": map[string]any{"assets": bindings, "documents": map[string]any{}}}
	}
	with, blank := true, false
	theirs := f.uploaded(t, f.space, f.member, docx, "theirs.docx")
	wrongSize := blueprint("office_text", &with, digest, f.content.String())
	wrongSize["assets"].(map[string]any)[digest].(map[string]any)["size"] = 2
	wrongVersion := blueprint("office_text", &with, digest, f.content.String())
	wrongVersion["artifacts"].(map[string]any)["doc"].(map[string]any)["format_version"] = 2
	wrongEngine := blueprint("excalidraw", &with, digest, f.content.String())
	wrongEngine["nodes"].([]any)[0].(map[string]any)["data"].(map[string]any)["doc_type"] = "office_text"
	photo := f.uploaded(t, f.space, f.admin, "image/png", "photo.png")
	var photoDigest string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, photo).Scan(&photoDigest))
	badFormat := blueprint("office_text", &with, photoDigest, photo.String())
	badFormat["artifacts"].(map[string]any)["doc"].(map[string]any)["format"] = "image/png"
	wrongAssets := blueprint("office_text", &with, digest, f.content.String())
	wrongAssets["artifacts"].(map[string]any)["doc"].(map[string]any)["assets"] = []string{digest}
	noManifest := blueprint("office_text", &with, digest, f.content.String())
	delete(noManifest, "assets")
	noChoiceSets := blueprint("office_text", &with, digest, f.content.String())
	delete(noChoiceSets, "choiceSets")
	noLabels := blueprint("office_text", &with, digest, f.content.String())
	delete(noLabels, "labels")
	noCaptureBindings := blueprint("office_text", &with, digest, f.content.String())
	delete(noCaptureBindings["bindings"].(map[string]any), "documents")
	extraAsset := blueprint("office_text", &with, digest, f.content.String())
	extraAsset["assets"].(map[string]any)[photoDigest] = map[string]any{"digest": photoDigest, "size": 1}
	extraAsset["bindings"].(map[string]any)["assets"].(map[string]string)[photoDigest] = "/api/files/" + uuid.NewString()
	extraLink := blueprint("office_text", &with, digest, f.content.String())
	extraLink["links"] = []any{map[string]any{"owner": "doc", "role": "reference", "uri": "https://example.test"}}
	invalidPolicy := blueprint("office_text", &with, digest, f.content.String())
	invalidPolicy["nodes"].([]any)[0].(map[string]any)["data"].(map[string]any)["update_policy"] = "everyone"
	invalidProfile := blueprint("office_text", &with, digest, f.content.String())
	invalidProfile["nodes"].([]any)[0].(map[string]any)["profile"] = "Unexpected profile"
	noAttributes := blueprint("office_text", &with, digest, f.content.String())
	delete(noAttributes["nodes"].([]any)[0].(map[string]any), "attributes")
	for _, refused := range []any{
		blueprint("office_text", nil, digest, f.content.String()),
		blueprint("office_text", &blank, digest, f.content.String()),
		blueprint("office_text", &with, "", ""),
		blueprint("office_text", &with, strings.Repeat("0", 64), f.content.String()),
		blueprint("office_text", &with, digest, "not-a-file"),
		blueprint("office_sheet", &with, digest, f.content.String()),
		wrongSize, wrongVersion, wrongEngine, badFormat, wrongAssets, noManifest, noChoiceSets, noLabels, noCaptureBindings,
		extraAsset, extraLink, invalidPolicy, invalidProfile, noAttributes, "not a blueprint",
	} {
		_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "blueprint": refused})
		require.Equal(t, []string{"VALIDATION"}, codes, "%v", refused)
	}
	canonicalID := f.content.String()
	for _, id := range []string{canonicalID, strings.ReplaceAll(canonicalID, "-", ""), "urn:uuid:" + canonicalID, "%7B" + canonicalID + "%7D"} {
		rawLocator := blueprint("office_text", &with, digest, canonicalID)
		rawLocator["nodes"].([]any)[0].(map[string]any)["profile"].(map[string]any)["description"] = "[Source](/api/files/" + id + ")then continue."
		created, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "blueprint": rawLocator})
		require.Empty(t, codes, "raw file locator: %s", id)
		var description string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, created).Scan(&description))
		require.NotContains(t, description, id)
	}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file`).Scan(&copies))
	for _, missing := range []map[string]any{blueprint("office_text", &with, digest, uuid.NewString()), blueprint("office_text", &with, digest, theirs.String())} {
		_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "blueprint": missing})
		require.Equal(t, []string{"NOT_FOUND"}, codes, "missing and unreadable files are masked before digest verification")
	}
	var filesAfterRefusal int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file`).Scan(&filesAfterRefusal))
	require.Equal(t, copies, filesAfterRefusal, "the refused blueprint writes no file row")
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "EXCALIDRAW", "blueprint": blueprint("excalidraw", &with, digest, f.content.String())})
	require.Equal(t, []string{"VALIDATION"}, codes, "an Office file is not a valid whiteboard snapshot")
	snapshot := encodePostCopySnapshot(t, false, nil)
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	snapshotFile := storePostCopySnapshot(t, f, actor, f.whiteboard, snapshot)
	snapshotHash := sha256.Sum256(snapshot)
	snapshotAsset := hex.EncodeToString(snapshotHash[:])
	board := blueprint("excalidraw", &with, snapshotAsset, snapshotFile.String())
	board["bindings"].(map[string]any)["assets"].(map[string]string)[snapshotAsset] = publicOrigin + "/api/files/" + snapshotFile.String()
	board["assets"].(map[string]any)[snapshotAsset].(map[string]any)["size"] = len(snapshot)
	board["artifacts"].(map[string]any)["doc"].(map[string]any)["format"] = "application/octet-stream"
	copiedBoard, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "EXCALIDRAW", "blueprint": board})
	require.Empty(t, codes)
	_, copiedSnapshot := readPostCopySnapshot(t, f, actor, copiedBoard)
	require.Equal(t, snapshot, copiedSnapshot)

	foreign := blueprint("office_text", &with, digest, f.content.String())
	foreign["bindings"].(map[string]any)["assets"].(map[string]string)[digest] = "https://foreign.example.test/api/files/" + f.content.String()
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "blueprint": foreign})
	require.Equal(t, []string{"VALIDATION"}, codes)
	portable := blueprint("office_text", &with, digest, f.content.String())
	portable["bindings"].(map[string]any)["assets"].(map[string]string)[digest] = publicOrigin + "/api/files/" + f.content.String()
	root := portable["nodes"].([]any)[0].(map[string]any)
	root["profile"].(map[string]any)["tagline"] = "Portable tagline"
	const prose = " Examples in prose: /api/files/catalog and /api/files/%"
	root["profile"].(map[string]any)["description"] = "[Native file](blueprint-asset://" + digest + ")" + prose
	root["profile"].(map[string]any)["location"] = map[string]any{"city": "Delft"}
	root["data"].(map[string]any)["settings"] = map[string]any{"original_mime": docx}
	root["data"].(map[string]any)["update_policy"] = "contributors"
	fromTemplate, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "blueprint": portable})
	require.Empty(t, codes)
	content = f.officeContent(t, fromTemplate)
	require.Equal(t, []any{"office_text", "From template", true}, []any{content.DocType, f.displayName(t, fromTemplate),
		f.sameBytes(t, fromTemplate, f.content)})
	var tagline, description, city, originalMIME, policy string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.tagline,p.description,p.location->>'city',d.settings->>'original_mime',(f.value).string_value
 FROM document d JOIN profile p ON p.entity_id=d.id JOIN entity_fact f ON f.entity_id=d.id AND f.fact_id='content_update' WHERE d.id=$1`, fromTemplate).
		Scan(&tagline, &description, &city, &originalMIME, &policy))
	var inline uuid.UUID
	var sameBlob bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.id,f.content_hash=(SELECT content_hash FROM file WHERE id=$2)
 FROM file f WHERE f.owner_entity_id=$1 AND f.id<>$2`,
		fromTemplate, content.File).Scan(&inline, &sameBlob))
	require.True(t, sameBlob, "the About link and the Office body are separate uses of the same blob")
	require.Equal(t, []string{"Portable tagline", "[Native file](/api/files/" + inline.String() + ")" + prose, "Delft", docx, "contributors"},
		[]string{tagline, description, city, originalMIME, policy})
	for _, id := range []uuid.UUID{imported, copied, fromTemplate} {
		require.EqualValues(t, 1, f.officeContent(t, id).Version, "the copied body is ready for template use and capture")
	}
	blankBlueprint := blueprint("office_sheet", &blank, "", "")
	blankBlueprint["nodes"].([]any)[0].(map[string]any)["data"].(map[string]any)["settings"] = map[string]any{"original_mime": "text/csv"}
	emptySheet, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_SHEET", "blueprint": blankBlueprint})
	require.Empty(t, codes)
	require.Equal(t, []any{"office_sheet", "From template.xlsx", int64(0), int64(0)}, []any{f.officeContent(t, emptySheet).DocType,
		f.officeContent(t, emptySheet).Name, f.officeContent(t, emptySheet).Size, f.officeContent(t, emptySheet).Version},
		"a blueprint declared blank has an uninitialized Office placeholder")
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT settings->>'original_mime' FROM document WHERE id=$1`, emptySheet).Scan(&originalMIME))
	require.Equal(t, "text/csv", originalMIME)

	expired := f.uploaded(t, f.space, f.admin, docx, "expired.docx")
	_, err = f.pool.Exec(t.Context(), `UPDATE file SET created_at=now()-interval '7 days',touched_at=now()-interval '7 days' WHERE id=$1`, expired)
	require.NoError(t, err)
	_, codes = f.createDocument(t, f.admin, map[string]any{"parent": f.space, "docType": "OFFICE_TEXT", "file": expired})
	require.Empty(t, codes, "its creator still reads an upload past the staging grace, so it may become a document")
}
