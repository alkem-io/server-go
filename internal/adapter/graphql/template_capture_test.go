package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const captureMutation = `mutation Capture($scope: UUID!, $kind: TemplateKind!, $source: UUID, $recursive: Boolean, $init: TemplateInitInput,
 $about: UpdateAboutInput, $handle: String) { result: createTemplate(scope: $scope, kind: $kind, source: $source, recursive: $recursive, init: $init,
  about: $about, handle: $handle) { node { id } omissions { path code } } }`

// memoryFiles is the File container's internal ingest and blob read: blobs by digest, files as rows, and the digests read.
// between runs at a capture's staging, after its observation and before its write.
type memoryFiles struct {
	pool    *pgxpool.Pool
	mu      sync.Mutex
	blobs   map[[sha256.Size]byte][]byte
	read    map[[sha256.Size]byte]bool
	between func()
}

func (m *memoryFiles) ReadBlob(_ context.Context, hash [sha256.Size]byte, _ int64) ([]byte, error) {
	m.mu.Lock()
	between := m.between
	m.between = nil
	data, ok := m.blobs[hash]
	m.read[hash] = true
	m.mu.Unlock()
	if between != nil {
		between()
	}
	if !ok {
		return nil, domain.ErrNotFound
	}
	return bytes.Clone(data), nil
}

// betweenPhases runs change while the next capture stages, then returns that capture's result.
func (f *captureFixture) betweenPhases(t *testing.T, variables map[string]any, change string, args ...any) captureResult {
	t.Helper()
	f.files.mu.Lock()
	f.files.between = func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), change, args...)
		require.NoError(t, err)
	}
	f.files.mu.Unlock()
	return f.capture(t, f.admin, variables)
}

func (m *memoryFiles) Ingest(ctx context.Context, file app.InternalFileCreate, content []byte) (uuid.UUID, error) {
	return m.store(ctx, file.Bucket, file.Creator, nil, file.Name, file.MIME, content)
}

// store writes a blob and one file row on it, owned by owner when given.
func (m *memoryFiles) store(ctx context.Context, bucket, creator uuid.UUID, owner *uuid.UUID, name, mime string, content []byte) (uuid.UUID, error) {
	hash := sha256.Sum256(content)
	m.mu.Lock()
	m.blobs[hash] = bytes.Clone(content)
	m.mu.Unlock()
	metadata := fmt.Sprintf(`{"format":%q,"format_version":1}`, mime)
	id := uuid.Must(uuid.NewV7())
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SET LOCAL session_replication_role=replica`, nil},
		{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),$2,true)
 ON CONFLICT DO NOTHING`, []any{hash[:], len(content)}},
		{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,owner_entity_id,attachment_state)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,CASE WHEN $9::uuid IS NULL THEN 'never' ELSE 'attached' END)`,
			[]any{id, bucket, hash[:], mime, len(content), name, metadata, creator, owner}},
	} {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			return uuid.Nil, err
		}
	}
	return id, tx.Commit(ctx)
}

type captureFixture struct {
	*createSpaceFixture
	store                    *postgres.Store
	files                    *memoryFiles
	space, sub, post, board  uuid.UUID
	asset, office, unrelated uuid.UUID
	boardHash                [sha256.Size]byte
}

func newCaptureFixture(t *testing.T) *captureFixture {
	t.Helper()
	ctx := t.Context()
	f := &captureFixture{createSpaceFixture: newCreateSpaceFixture(t)}
	// The File container's writes are outside Core's statement budget.
	f.files = &memoryFiles{pool: f.pool, blobs: map[[sha256.Size]byte][]byte{}, read: map[[sha256.Size]byte]bool{}}
	traced := f.pool.Config()
	traced.ConnConfig.Tracer = postgres.SQLTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, traced)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f.pool = pool
	f.store = postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
	f.handler = f.serve(&app.DocumentService{Tx: f.store, Files: f.files})
	created := f.create(t, f.admin, map[string]any{"account": f.account.String(), "blueprint": blueprint("Captured source", nil)})
	require.Empty(t, created.Errors)
	f.space = created.Data.CreateSpace.Node.ID
	f.entitled(t, true)
	f.sub = f.subspace(t, f.space, "Captured child")
	// a document post: an Excalidraw content with a bound image and an unrelated UUID in its text, a richtext response default
	f.post = f.documentPost(t, f.space)
	f.board = f.document(t, f.post, "Board", "excalidraw", "content")
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, f.board).Scan(&bucket))
	f.asset, err = f.files.store(ctx, bucket, f.admin, &f.board, "image.png", "image/png", []byte("png bytes"))
	require.NoError(t, err)
	f.unrelated = uuid.New()
	board := yjs.NewDoc("source board")
	defer board.Destroy()
	board.GetMap("files").Set("image", f.asset.String())
	board.GetMap("elements").Set("image", yjs.NewYMap(map[string]any{"type": "image", "fileId": "image"}))
	board.GetMap("elements").Set("label", yjs.NewYMap(map[string]any{"type": "text", "text": f.unrelated.String()}))
	snapshot, err := yjs.EncodeStateAsUpdateV2(board, nil)
	require.NoError(t, err)
	f.boardHash = sha256.Sum256(snapshot)
	f.content(t, f.board, "board.yjs", "application/octet-stream", snapshot)
	f.office = f.document(t, f.post, "Memo", "office_text", "response_default")
	f.content(t, f.office, "memo.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", []byte("docx bytes"))
	return f
}

// serve is the capture and createSpace surface over documents; a core without the File container has no Files (cmd/core
// documentService without FILE_INTERNAL_URL).
func (f *captureFixture) serve(documents *app.DocumentService) http.Handler {
	creation := app.Creation{Repo: f.store, Documents: documents}
	reader := &app.SubtreeService{Repository: f.store, Accounts: f.store}
	return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: f.store},
			SpaceCreate: &creation, TemplateWrites: &app.TemplateWriteService{Tx: f.store, Snapshot: f.store, Documents: documents},
			Post: &app.PostService{Tx: f.store}}}}), true, false)
}

// entitled gives or takes the source space's save-as-template entitlement, with the Office one its copies take.
func (f *captureFixture) entitled(t *testing.T, on bool) {
	t.Helper()
	if !on {
		_, err := f.pool.Exec(t.Context(), `DELETE FROM plan_assignment WHERE target_entity_id=$1`, f.space)
		require.NoError(t, err)
		return
	}
	var plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id`, "capture-"+uuid.NewString()).Scan(&plan))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 VALUES($1,'space-flag-save-as-template',1),($1,'space-flag-office-documents',1)`, plan)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, plan, f.space)
	require.NoError(t, err)
}

func (f *captureFixture) subspace(t *testing.T, parent uuid.UUID, name string) (id uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,'{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,
 "subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$4)`,
		parent, "cap-"+uuid.NewString()[:8], name, f.admin).Scan(&id))
	_, err := f.pool.Exec(ctx, `WITH set AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,a.id,COALESCE(a.options->>'instance_name','default'),cs.settings FROM attribute_type a
 JOIN choice_set cs ON cs.attribute_type_id=a.id AND cs.owner_entity_id=$2 WHERE a.namespace='core' AND a.name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT id,'Backlog',0,$3 FROM set`, id, parent, f.admin)
	require.NoError(t, err)
	return id
}

func (f *captureFixture) documentPost(t *testing.T, space uuid.UUID) (post uuid.UUID) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,stage_id,content_kind,allowed_response_types,sort_order,settings,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Document post',NULL,NULL,$2),c.id,'document',ARRAY['collabora_document'],-1,'{}','{"allowed_document_types":["office_text"]}'
 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order LIMIT 1 RETURNING id`, space, f.admin).Scan(&post))
	return post
}

func (f *captureFixture) document(t *testing.T, post uuid.UUID, name, docType, role string) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role,content_version)
 SELECT create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,$4::authz_entity_kind),$4::authz_entity_kind,$5,1 RETURNING id`,
		post, name, f.admin, docType, role).Scan(&id))
	return id
}

func (f *captureFixture) content(t *testing.T, document uuid.UUID, name, mime string, content []byte) uuid.UUID {
	t.Helper()
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_bucket($1)`, document).Scan(&bucket))
	file, err := f.files.store(t.Context(), bucket, f.admin, &document, name, mime, content)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET content_file_id=$2 WHERE id=$1`, document, file)
	require.NoError(t, err)
	return file
}

func (f *captureFixture) boardSnapshot(t *testing.T, hash []byte) *yjs.Doc {
	t.Helper()
	f.files.mu.Lock()
	data := f.files.blobs[[sha256.Size]byte(hash)]
	f.files.mu.Unlock()
	require.NotEmpty(t, data)
	snapshot := yjs.NewDoc("captured board")
	t.Cleanup(snapshot.Destroy)
	require.NoError(t, yjs.ApplyUpdateV2(snapshot, data, nil))
	return snapshot
}

type captureResult struct {
	ID        uuid.UUID
	Omissions []struct{ Path, Code string }
	Codes     []string
	Messages  []string
	Budget    testkit.BudgetSample
}

func (f *captureFixture) capture(t *testing.T, actor uuid.UUID, variables map[string]any) captureResult {
	t.Helper()
	if _, given := variables["about"]; !given {
		variables["about"] = map[string]any{"displayName": "Captured template"}
	}
	return f.writeTemplate(t, actor, captureMutation, variables)
}

func (f *captureFixture) writeTemplate(t *testing.T, actor uuid.UUID, query string, variables map[string]any) captureResult {
	t.Helper()
	context := app.ActorContext{Anonymous: true}
	if actor != uuid.Nil {
		context = app.ActorContext{Requester: actor, Effective: actor}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), context)))
	}))
	defer server.Close()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	started := time.Now()
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var result struct {
		Data struct {
			Result *struct {
				Node      struct{ ID uuid.UUID }
				Omissions []struct{ Path, Code string }
			}
		}
		Extensions struct{ SQLQueries, SQLControls int }
		Errors     []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	out := captureResult{Budget: testkit.BudgetSample{SQLQueries: result.Extensions.SQLQueries,
		SQLControls: result.Extensions.SQLControls, Elapsed: time.Since(started)}}
	for _, e := range result.Errors {
		out.Codes, out.Messages = append(out.Codes, e.Extensions.Code), append(out.Messages, e.Message)
	}
	if result.Data.Result != nil {
		out.ID, out.Omissions = result.Data.Result.Node.ID, result.Data.Result.Omissions
	}
	return out
}

func TestTemplateSourceRefresh(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newCaptureFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view)
 VALUES(500000,'identity','exact',$1,'direct'),(500001,'identity','exact',$2,'direct')`, f.member, f.outsider)
	require.NoError(t, err)
	const mutation = `mutation($id:UUID!,$source:UUID,$recursive:Boolean,$about:UpdateAboutInput,$settings:JSON){
 result:updateTemplate(input:{id:$id,source:$source,recursive:$recursive,about:$about,settings:$settings}){node{id} omissions{path code}}
}`
	for i, sample := range []struct {
		kind, bodyType, name string
		source               uuid.UUID
	}{
		{"SPACE", "space", "Refreshed space", f.space},
		{"POST", "post", "Refreshed post", f.post},
	} {
		initial := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": sample.kind, "source": sample.source})
		require.Empty(t, initial.Codes, initial.Messages)
		var previousBody uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type=$2`,
			initial.ID, sample.bodyType).Scan(&previousBody))
		oldOffice, _, oldDigest := f.bodyDocument(t, initial.ID, "Memo")
		oldBoard, _, _ := f.bodyDocument(t, initial.ID, "Board")
		_, err := f.pool.Exec(ctx, `UPDATE document SET wopi_lock='old-template-editor',wopi_lock_expires_at=now()+interval '1 hour' WHERE id=$1`, oldOffice)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `UPDATE profile SET display_name=$2 WHERE entity_id=$1`, sample.source, sample.name)
		require.NoError(t, err)

		vars := map[string]any{"id": initial.ID, "source": sample.source, "recursive": false}
		fileCount := f.count(t, `SELECT count(*) FROM file`)
		vars["settings"] = []any{}
		require.Equal(t, []string{"VALIDATION"}, f.writeTemplate(t, f.admin, mutation, vars).Codes)
		require.Equal(t, fileCount, f.count(t, `SELECT count(*) FROM file`), "invalid settings do not stage files")
		delete(vars, "settings")
		_, err = f.pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 VALUES($1,$2,500000,'UPDATE',false),($3,$4,500001,'UPDATE',false)`, 500000+2*i, sample.source, 500001+2*i, initial.ID)
		require.NoError(t, err)
		f.pool.Reset()
		for _, caller := range []struct {
			actor, allowed uuid.UUID
		}{{f.member, sample.source}, {f.outsider, initial.ID}} {
			// Prove the fixture gives each caller one of the two operands.
			tx, err := f.pool.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, caller.actor.String())
			require.NoError(t, err)
			var allowed []uuid.UUID
			require.NoError(t, tx.QueryRow(ctx, `SELECT ARRAY(SELECT target FROM authz_evaluate(
 ARRAY[ROW($1::uuid,'UPDATE')::authz_demand,ROW($2::uuid,'UPDATE')::authz_demand],false) WHERE allowed)`, sample.source, initial.ID).Scan(&allowed))
			require.NoError(t, tx.Rollback(ctx))
			require.Equal(t, []uuid.UUID{caller.allowed}, allowed)
			refused := f.writeTemplate(t, caller.actor, mutation, vars)
			require.Equal(t, []string{"FORBIDDEN"}, refused.Codes)
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM document WHERE id=$1`, oldOffice), "the refused refresh keeps the old editor")
			require.Equal(t, sample.bodyType, f.text(t, `SELECT entity_type::text FROM entity WHERE id=$1 AND parent_id=$2`, previousBody, initial.ID))
		}
		inside := map[string]any{"id": initial.ID, "source": previousBody, "recursive": false}
		require.Equal(t, []string{"FORBIDDEN"}, f.writeTemplate(t, f.admin, mutation, inside).Codes)
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM document WHERE id=$1`, oldOffice))
		refreshed := f.writeTemplate(t, f.admin, mutation, vars)
		require.Empty(t, refreshed.Codes, refreshed.Messages)
		require.Empty(t, refreshed.Omissions)
		t.Logf("%s refresh: %d SQL sends for the fixture with documents", sample.kind, refreshed.Budget.SQLQueries)
		require.Equal(t, initial.ID, refreshed.ID)
		require.Equal(t, "tombstone", f.text(t, `SELECT entity_type::text FROM entity WHERE id=$1`, previousBody))
		require.Equal(t, "tombstone", f.text(t, `SELECT entity_type::text FROM entity WHERE id=$1`, oldOffice))
		require.Zero(t, f.count(t, `SELECT count(*) FROM document WHERE id=$1`, oldOffice))
		for _, id := range []uuid.UUID{oldOffice, oldBoard} {
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM outbox WHERE kind='document.deleted.v1' AND aggregate_id=$1`, id))
		}
		newOffice, _, newDigest := f.bodyDocument(t, initial.ID, "Memo")
		require.NotEqual(t, oldOffice, newOffice)
		require.Equal(t, oldDigest, newDigest)
		require.Equal(t, sample.name, f.text(t, `SELECT p.display_name FROM entity e JOIN profile p ON p.entity_id=e.id
 WHERE e.parent_id=$1 AND e.entity_type=$2`, initial.ID, sample.bodyType))
		if sample.kind == "SPACE" {
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='space'`, initial.ID))
		}
		metadata := f.writeTemplate(t, f.admin, mutation, map[string]any{"id": initial.ID, "about": map[string]any{"displayName": "Renamed template"}})
		require.Empty(t, metadata.Codes, metadata.Messages)
		stillOffice, _, _ := f.bodyDocument(t, initial.ID, "Memo")
		require.Equal(t, newOffice, stillOffice, "editing metadata retains the refreshed body")

		samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
		for range cap(samples) {
			again := f.writeTemplate(t, f.admin, mutation, vars)
			require.Empty(t, again.Codes, again.Messages)
			require.Positive(t, again.Budget.SQLQueries)
			samples = append(samples, again.Budget)
		}
		testkit.AssertBudget(t, mutation, "refresh "+sample.kind+" with two document slots", samples)
	}
}

// refusedCapture is a capture refused with code that writes nothing.
func (f *captureFixture) refusedCapture(t *testing.T, actor uuid.UUID, variables map[string]any, code string) {
	t.Helper()
	templates := f.count(t, `SELECT count(*) FROM template`)
	rows := f.rows(t)
	result := f.capture(t, actor, variables)
	require.Equal(t, []string{code}, result.Codes)
	require.Equal(t, templates, f.count(t, `SELECT count(*) FROM template`))
	require.Equal(t, rows, f.rows(t), "a refused capture writes nothing")
}

// bodyDocument is the copy, under the template captured as root, of the source document named name.
func (f *captureFixture) bodyDocument(t *testing.T, root uuid.UUID, name string) (document, file uuid.UUID, hash []byte) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT d.id,f.id,f.content_hash FROM entity_subtree($1) x JOIN document d ON d.id=x.id
 JOIN profile p ON p.entity_id=d.id JOIN file f ON f.id=d.content_file_id WHERE p.display_name=$2`, root, name).Scan(&document, &file, &hash))
	return document, file, hash
}

func TestTemplateCaptureAdmission(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	ctx := t.Context()
	space := map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space}

	// a space with its subspace, its document post and the documents' pinned artifacts
	captured := f.capture(t, f.admin, space)
	require.Empty(t, captured.Codes, captured.Messages)
	require.Empty(t, captured.Omissions)
	var source uuid.UUID
	var capturedAt bool
	var settings string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT source_entity_id,captured_at IS NOT NULL,settings::text FROM template WHERE id=$1`, captured.ID).Scan(&source, &capturedAt, &settings))
	require.Equal(t, f.space, source)
	require.True(t, capturedAt)
	require.JSONEq(t, `{"level":0}`, settings)
	require.Equal(t, 2, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='space'`, captured.ID), "the body and the subspace")
	board, boardFile, boardHash := f.bodyDocument(t, captured.ID, "Board")
	snapshot := f.boardSnapshot(t, boardHash)
	var copiedAsset uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM file WHERE owner_entity_id=$1 AND id<>$2`, board, boardFile).Scan(&copiedAsset))
	require.NotEqual(t, f.asset, copiedAsset)
	require.Equal(t, copiedAsset.String(), snapshot.GetMap("files").Get("image"), "the bound asset is rebound")
	require.Equal(t, f.unrelated.String(), snapshot.GetMap("elements").Get("label").(*yjs.YMap).Get("text"), "unrelated text is preserved")
	_, _, officeHash := f.bodyDocument(t, captured.ID, "Memo")
	require.Equal(t, sha256.Sum256([]byte("docx bytes")), [sha256.Size]byte(officeHash), "the Office response default on its observed blob")

	// recursive:false keeps the root with its posts, without the subspace
	flat := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space, "recursive": false})
	require.Empty(t, flat.Codes)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='space'`, flat.ID))
	require.Equal(t, f.count(t, `SELECT count(*) FROM entity e JOIN post p ON p.id=e.id WHERE e.parent_id=$1`, f.space),
		f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='post'`, flat.ID), "the root's posts")

	// a subspace and a callout
	child := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.sub})
	require.Empty(t, child.Codes)
	require.Equal(t, `{"level": 1}`, f.text(t, `SELECT settings::text FROM template WHERE id=$1`, child.ID))
	post := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "POST", "source": f.post})
	require.Empty(t, post.Codes)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity e JOIN post p ON p.id=e.id WHERE e.parent_id=$1`, post.ID))
	require.Equal(t, 2, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN document d ON d.id=x.id`, post.ID))

	// refusals write nothing: the gate, the kind, source with init
	f.refusedCapture(t, f.outsider, space, "FORBIDDEN")
	f.refusedCapture(t, uuid.Nil, space, "FORBIDDEN")
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.post}, "VALIDATION")
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space,
		"init": map[string]any{"section": map[string]any{"value": "x"}}}, "VALIDATION")
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "GUIDELINES", "source": f.space}, "UNAVAILABLE")
	var body uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='space'`, captured.ID).Scan(&body))
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": body}, "FORBIDDEN")
	f.entitled(t, false)
	f.refusedCapture(t, f.admin, space, "FORBIDDEN")
	f.entitled(t, true)

	// between the phases: an in-place edit keeps the observed version, and a released preview is no part of the capture
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, f.board).Scan(&bucket))
	preview, err := f.files.store(ctx, bucket, f.admin, &f.board, "preview.png", "image/png", []byte("preview bytes"))
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE document SET preview_file_id=$2 WHERE id=$1`, f.board, preview)
	require.NoError(t, err)
	changed := f.boardSnapshot(t, f.boardHash[:])
	changed.GetMap("elements").Set("added", yjs.NewYMap(map[string]any{"type": "text", "text": "edited in place"}))
	changedBytes, err := yjs.EncodeStateAsUpdateV2(changed, nil)
	require.NoError(t, err)
	newBlob := sha256.Sum256(changedBytes)
	f.files.mu.Lock()
	f.files.blobs[newBlob] = changedBytes
	f.files.mu.Unlock()
	edited := f.betweenPhases(t, space, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed)
 VALUES($2,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),$4,true) ON CONFLICT DO NOTHING),
 f AS (UPDATE file SET content_hash=$2,size=$4 WHERE id IN ((SELECT content_file_id FROM document WHERE id=$1),(SELECT content_file_id FROM document WHERE id=$3)))
 UPDATE document SET preview_file_id=NULL WHERE id=$1`, f.board, newBlob[:], f.office, len(changedBytes))
	require.Empty(t, edited.Codes, edited.Messages)
	_, _, editedOffice := f.bodyDocument(t, edited.ID, "Memo")
	require.Equal(t, sha256.Sum256([]byte("docx bytes")), [sha256.Size]byte(editedOffice), "the observed Office version")
	editedBoard, editedFile, editedHash := f.bodyDocument(t, edited.ID, "Board")
	editedSnapshot := f.boardSnapshot(t, editedHash)
	require.Equal(t, f.unrelated.String(), editedSnapshot.GetMap("elements").Get("label").(*yjs.YMap).Get("text"), "the observed Yjs version")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM file WHERE owner_entity_id=$1 AND id<>$2`, editedBoard, editedFile), "the bound asset only, no preview")

	// A released asset is omitted. Structural edits during capture still refuse the write.
	var asset string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT to_jsonb(f) FROM file f WHERE id=$1`, f.asset).Scan(&asset))
	released := f.betweenPhases(t, space, `DELETE FROM file WHERE id=$1`, f.asset)
	require.Empty(t, released.Codes, released.Messages)
	require.Len(t, released.Omissions, 1)
	require.Equal(t, "REFERENCE_UNAVAILABLE", released.Omissions[0].Code)
	_, _, releasedHash := f.bodyDocument(t, released.ID, "Board")
	require.Nil(t, f.boardSnapshot(t, releasedHash).GetMap("files").Get("image"))
	_, err = f.pool.Exec(ctx, `INSERT INTO file SELECT * FROM jsonb_populate_record(NULL::file,$1::jsonb)`, asset)
	require.NoError(t, err)
	templates := f.count(t, `SELECT count(*) FROM template`)
	renamed := f.betweenPhases(t, space, `UPDATE profile SET display_name='Renamed child' WHERE entity_id=$1`, f.sub)
	require.Equal(t, []string{"CONFLICT"}, renamed.Codes)
	added := f.betweenPhases(t, space, `INSERT INTO post(id,stage_id,content_kind,sort_order,settings,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Added post',NULL,NULL,$2),stage_id,'text',-2,'{}','{}' FROM post WHERE id=$3`, f.space, f.admin, f.post)
	require.Equal(t, []string{"CONFLICT"}, added.Codes)
	require.Equal(t, templates, f.count(t, `SELECT count(*) FROM template`), "a refused capture writes nothing")

	// config's add-copy-remove: the write copies the observation's rows by value and reads no source row, so what
	// is added after the observation, and removed again whenever, never reaches the template: a tag value with its label
	// (what setLabels writes, actor_repo.go:148-154, 321-341), an event-type label in place of the observed one, a link of
	// the post and a reference from it, none of which moves an updated_at
	eventType := `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id
 AND a.namespace='core' AND a.name='event_type' WHERE cs.owner_entity_id=platform_id() ORDER BY c.sort_order,c.id`
	purpose := `(SELECT id FROM attribute_type WHERE namespace='core' AND name='purpose')`
	gallery, err := f.files.store(ctx, bucket, f.admin, &f.post, "gallery.png", "image/png", []byte("gallery bytes"))
	require.NoError(t, err)
	lateImage, err := f.files.store(ctx, bucket, f.admin, &f.post, "late.png", "image/png", []byte("late gallery bytes"))
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `WITH attribute AS (INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 VALUES($1,`+purpose+`,'"observed purpose"',$3) ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value),
 image AS (INSERT INTO gallery_item(owner_entity_id,file_id,sort_order,created_by) VALUES($2,$4,0,$3))
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($2,$5,'item')`, f.space, f.post, f.admin, gallery, f.sub)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `WITH set AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,a.id,COALESCE(a.options->>'instance_name','default'),'{}' FROM attribute_type a WHERE a.namespace='core' AND a.name='tags' RETURNING id),
 value AS (INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT id,'observed',0,$2 FROM set RETURNING id),
 label AS (INSERT INTO label(entity_id,value_id,sort_order) SELECT $1,id,0 FROM value UNION ALL SELECT $1,e.id,0 FROM (`+eventType+` LIMIT 1) e)
 INSERT INTO link(owner_entity_id,role,uri,sort_order,created_by) SELECT $1,a.id,'https://observed.example',0,$2
 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='website'`, f.post, f.admin)
	require.NoError(t, err)
	copied := f.betweenPhases(t, space, `WITH attribute AS (UPDATE entity_attribute SET value='"captured purpose"' WHERE entity_id=$4
  AND attribute_type_id=`+purpose+`),
 image AS (INSERT INTO gallery_item(owner_entity_id,file_id,sort_order,created_by) VALUES($1,$5,1,$2)),
 value AS (INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT cs.id,'captured',1,$2 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='tags'
 WHERE cs.owner_entity_id=$1 RETURNING id),
 label AS (INSERT INTO label(entity_id,value_id,sort_order) SELECT $1,id,1 FROM value),
 event AS (UPDATE label SET value_id=(`+eventType+` OFFSET 1 LIMIT 1) WHERE entity_id=$1 AND value_id=(`+eventType+` LIMIT 1)),
 link AS (INSERT INTO link(owner_entity_id,role,uri,sort_order,created_by) SELECT $1,a.id,'https://captured.example',1,$2
  FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='website')
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$3,'item')`, f.post, f.admin, f.space, f.space, lateImage)
	require.Empty(t, copied.Codes, copied.Messages)
	_, err = f.pool.Exec(ctx, `WITH attribute AS (UPDATE entity_attribute SET value='"observed purpose"' WHERE entity_id=$2
  AND attribute_type_id=`+purpose+`),
 image AS (DELETE FROM gallery_item WHERE owner_entity_id=$1 AND file_id=$3),
 label AS (DELETE FROM label WHERE entity_id=$1 AND value_id IN (SELECT id FROM choice WHERE value='captured')),
 event AS (UPDATE label SET value_id=(`+eventType+` LIMIT 1) WHERE entity_id=$1 AND value_id=(`+eventType+` OFFSET 1 LIMIT 1)),
 link AS (DELETE FROM link WHERE owner_entity_id=$1 AND uri='https://captured.example'),
 reference AS (DELETE FROM entity_reference WHERE owner_entity_id=$1 AND target_entity_id=$2)
 DELETE FROM choice c USING choice_set cs WHERE cs.id=c.choice_set_id AND cs.owner_entity_id=$1 AND c.value='captured'`, f.post, f.space, lateImage)
	require.NoError(t, err)
	carriers := func(post uuid.UUID) (tags, events, links, images []string, references int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 ARRAY(SELECT c.value FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.name='tags' JOIN choice c ON c.choice_set_id=cs.id
  WHERE cs.owner_entity_id=$1 ORDER BY c.value),
 ARRAY(SELECT c.value FROM label l JOIN choice c ON c.id=l.value_id JOIN choice_set cs ON cs.id=c.choice_set_id
  WHERE l.entity_id=$1 AND cs.owner_entity_id=platform_id() ORDER BY c.value),
 ARRAY(SELECT l.uri FROM link l WHERE l.owner_entity_id=$1 ORDER BY l.uri),
 ARRAY(SELECT encode(f.content_hash,'hex') FROM gallery_item g JOIN file f ON f.id=g.file_id WHERE g.owner_entity_id=$1 ORDER BY 1),
 (SELECT count(*) FROM entity_reference r WHERE r.owner_entity_id=$1)`, post).Scan(&tags, &events, &links, &images, &references))
		return tags, events, links, images, references
	}
	var copiedPost, copiedBody uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT x.id FROM entity_subtree($1) x JOIN post p ON p.id=x.id JOIN profile pr ON pr.entity_id=x.id
 WHERE pr.display_name='Document post'`, copied.ID).Scan(&copiedPost))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='space'`, copied.ID).Scan(&copiedBody))
	tags, events, links, images, references := carriers(copiedPost)
	sourceTags, sourceEvents, sourceLinks, sourceImages, sourceReferences := carriers(f.post)
	require.Equal(t, []string{"observed"}, sourceTags, "the source is back as observed")
	require.Len(t, sourceEvents, 1)
	require.Equal(t, []string{"https://observed.example"}, sourceLinks)
	require.Len(t, sourceImages, 1)
	require.Equal(t, 1, sourceReferences)
	require.Equal(t, sourceTags, tags, "the observed tags only")
	require.Equal(t, sourceEvents, events, "the observed label only")
	require.Equal(t, sourceLinks, links, "the observed links only")
	require.Equal(t, sourceImages, images, "the observed gallery only, on its blob")
	require.Equal(t, 1, references, "the observed reference only")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_reference r JOIN entity_subtree($1) x ON x.id=r.target_entity_id
 WHERE r.owner_entity_id=$2`, copied.ID, copiedPost), "to the subspace's copy")
	require.Equal(t, `"observed purpose"`, f.text(t, `SELECT value::text FROM entity_attribute WHERE entity_id=$1
 AND attribute_type_id=`+purpose, copiedBody), "the observed attribute value")

	// a callout captured with a location in its about: its readable reference to the subspace is copied
	callout := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "POST", "source": f.post,
		"about": map[string]any{"displayName": "Captured callout", "location": map[string]any{"city": "Observed"}}})
	require.Empty(t, callout.Codes, callout.Messages)
	require.Equal(t, "Observed", f.text(t, `SELECT location->>'city' FROM profile WHERE entity_id=$1`, callout.ID))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity e JOIN entity_reference r ON r.owner_entity_id=e.id
 WHERE e.parent_id=$1 AND r.target_entity_id=$2`, callout.ID, f.sub))

	// a pending document makes the captured template not ready, then ready
	_, err = f.pool.Exec(ctx, `UPDATE document SET content_version=0 WHERE id=$1`, board)
	require.NoError(t, err)
	f.planned(t, f.account, 1, 0)
	f.refused(t, f.admin, map[string]any{"account": f.account.String(), "template": captured.ID.String(), "blueprint": blueprint("Pending", nil)}, "TEMPLATE_NOT_READY")
	_, err = f.pool.Exec(ctx, `UPDATE document SET content_version=1 WHERE id=$1`, board)
	require.NoError(t, err)

	// createSpace from the captured template: its documents are independent copies, and the instance names its origin.
	// The instance takes its plans as soon as its root exists, before the copy, so the Office response default finds the
	// Office entitlement of the space plan its owner type is auto-assigned.
	_, err = f.pool.Exec(ctx, `UPDATE license_plan SET auto_assign_to=ARRAY[(SELECT o.entity_type FROM entity a JOIN entity o ON o.id=a.parent_id
 WHERE a.id=$2)] WHERE id=(SELECT plan_id FROM plan_assignment WHERE target_entity_id=$1)`, f.space, f.account)
	require.NoError(t, err)
	instance := f.create(t, f.admin, map[string]any{"account": f.account.String(), "template": captured.ID.String(), "blueprint": blueprint("From a capture", nil)})
	require.Empty(t, instance.Errors)
	_, _, instanceOffice := f.bodyDocument(t, instance.Data.CreateSpace.Node.ID, "Memo")
	require.Equal(t, sha256.Sum256([]byte("docx bytes")), [sha256.Size]byte(instanceOffice), "the Office document is copied into the instance")
	// a subspace created from it takes the Office entitlement of its existing top-level space
	subInstance := f.create(t, f.admin, map[string]any{"parent": f.space.String(), "template": captured.ID.String(), "blueprint": blueprint("Sub from a capture", nil)})
	require.Empty(t, subInstance.Errors)
	_, _, subOffice := f.bodyDocument(t, subInstance.Data.CreateSpace.Node.ID, "Memo")
	require.Equal(t, sha256.Sum256([]byte("docx bytes")), [sha256.Size]byte(subOffice), "the Office document is copied into the subspace")
	var origin uuid.UUID
	var originAt bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT origin_template_id,origin_captured_at IS NOT NULL FROM space WHERE id=$1`, instance.Data.CreateSpace.Node.ID).Scan(&origin, &originAt))
	require.Equal(t, captured.ID, origin)
	require.True(t, originAt)
	instanceBoard, instanceFile, _ := f.bodyDocument(t, instance.Data.CreateSpace.Node.ID, "Board")
	require.NotEqual(t, board, instanceBoard)
	require.NotEqual(t, boardFile, instanceFile)

	// a default slot not ready, and the tutorials slot, take the same gate: DEFAULT_UNAVAILABLE, no fallback
	pending := func(template uuid.UUID) {
		_, err := f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='space'),NULL,'Pending',NULL,NULL,$2,'richtext'),'richtext','standalone'`, template, f.admin)
		require.NoError(t, err)
	}
	pending(child.ID)
	_, err = f.pool.Exec(ctx, `INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES($1,'subspace_default',$2)`, f.space, child.ID)
	require.NoError(t, err)
	require.Equal(t, "subspace_default", f.refused(t, f.admin, map[string]any{"parent": f.space.String(), "blueprint": blueprint("Default pending", nil)},
		"DEFAULT_UNAVAILABLE").Errors[0].Extensions.Slot)
	var tutorials uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT template_id FROM template_default WHERE owner_entity_id=platform_id() AND slot='tutorials'`).Scan(&tutorials))
	pending(tutorials)
	f.planned(t, f.account, 1, 0)
	require.Equal(t, "tutorials", f.refused(t, f.admin, map[string]any{"account": f.account.String(), "tutorials": true,
		"blueprint": blueprint("Tutorials pending", nil)}, "DEFAULT_UNAVAILABLE").Errors[0].Extensions.Slot)
}

func (f *captureFixture) text(t *testing.T, query string, args ...any) (value string) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), query, args...).Scan(&value))
	return value
}

// TestTemplateCaptureReadDenied: a capturer who may UPDATE the source
// but not READ part of it. The denial is a type-level inheritance row excluding READ in this test's own database, the
// pattern of cmd/core/post_controls_test.go; those rows are built once per backend, so the pool is reset after the edit.
func TestTemplateCaptureReadDenied(t *testing.T) {
	t.Parallel()
	deny := func(t *testing.T, f *captureFixture, types ...string) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `UPDATE inheritance SET excluded=array_append(excluded,'READ'::authz_privilege)
 WHERE target_id IS NULL AND target_type::text=ANY($1) AND NOT 'READ'=ANY(excluded)`, types)
		require.NoError(t, err)
		f.pool.Reset()
	}
	// a capturer who holds the source space's admin role itself: UPDATE and CREATE there, every other READ only inherited;
	// no file of the fixture is theirs (a creator reads their own file)
	newCapturer := func(t *testing.T, f *captureFixture) (capturer uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_user_graph(NULL,$1,'Cap','Turer','Capturer')->>'user_id')::uuid`,
			uuid.NewString()+"@example.test").Scan(&capturer))
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')`, capturer, f.space)
		require.NoError(t, err)
		return capturer
	}
	t.Run("unreadable posts are omitted, nothing of them copied or read", func(t *testing.T) {
		t.Parallel()
		f := newCaptureFixture(t)
		capturer := newCapturer(t, f)
		deny(t, f, "post")
		read := false
		f.files.between = func() { read = true }
		captured := f.capture(t, capturer, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
		require.Empty(t, captured.Codes, captured.Messages)
		codes := map[string]int{}
		for _, omission := range captured.Omissions {
			codes[omission.Code]++
			require.NotContains(t, omission.Path, "-", "a blueprint-local path, never a UUID")
		}
		require.Equal(t, f.count(t, `SELECT count(*) FROM entity e JOIN post p ON p.id=e.id JOIN post_kind k ON k.kind=p.content_kind
 WHERE e.parent_id=$1 AND k.templatable AND p.stage_id IS NOT NULL`, f.space), codes["POST_UNAVAILABLE"], "every captured post: %v", codes)
		require.Equal(t, 2, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='space'`, captured.ID), "the body and its readable subspace")
		require.Zero(t, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type IN ('post','document')`, captured.ID))
		require.False(t, read, "no byte of an omitted post's documents is read")
	})
	t.Run("an unreadable subspace is omitted, nothing of it written or read", func(t *testing.T) {
		t.Parallel()
		f := newCaptureFixture(t)
		post := f.documentPost(t, f.sub)
		board := f.document(t, post, "Child board", "excalidraw", "content")
		f.content(t, board, "child.yjs", "application/octet-stream", []byte("child board bytes"))
		capturer := newCapturer(t, f)
		// a subspace's READ comes to its parent's admin by inheritance and by the parent-admin grant (criterion edge
		// parent_spaces); without both, the capturer READs the root, not the subspace
		_, err := f.pool.Exec(t.Context(), `DELETE FROM grant_rule g USING criterion c WHERE c.id=g.criterion AND c.edge='parent_spaces'
 AND g.target_type='space' AND g.privilege='READ'`)
		require.NoError(t, err)
		deny(t, f, "space")
		captured := f.capture(t, capturer, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
		require.Empty(t, captured.Codes, captured.Messages)
		require.Len(t, captured.Omissions, 1)
		require.Equal(t, "SUBSPACE_UNAVAILABLE", captured.Omissions[0].Code)
		require.Regexp(t, `^n\d+$`, captured.Omissions[0].Path, "the subspace's blueprint-local path")
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN entity e ON e.id=x.id WHERE e.entity_type='space'`, captured.ID), "the body only")
		require.Zero(t, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN profile p ON p.entity_id=x.id
 WHERE p.display_name IN ('Captured child','Child board')`, captured.ID), "nothing of the subspace is written")
		require.Equal(t, f.count(t, `SELECT count(*) FROM entity e JOIN post p ON p.id=e.id JOIN post_kind k ON k.kind=p.content_kind
 WHERE e.parent_id=$1 AND k.templatable AND p.stage_id IS NOT NULL`, f.space),
			f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN post p ON p.id=x.id`, captured.ID), "the root's posts, none of the subspace's")
		f.files.mu.Lock()
		defer f.files.mu.Unlock()
		require.False(t, f.files.read[sha256.Sum256([]byte("child board bytes"))], "no byte of the subspace is read")
		require.True(t, f.files.read[f.boardHash], "the root's board is staged")
	})
	t.Run("a template document its creator cannot READ fails createSpace NOT_FOUND", func(t *testing.T) {
		t.Parallel()
		f := newCaptureFixture(t)
		captured := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
		require.Empty(t, captured.Codes, captured.Messages)
		creator := newCapturer(t, f)
		deny(t, f, "document")
		f.refused(t, creator, map[string]any{"parent": f.space.String(), "template": captured.ID.String(),
			"blueprint": blueprint("Unreadable documents", nil)}, "NOT_FOUND")
	})
	t.Run("an unreadable document under a readable post fails the capture", func(t *testing.T) {
		t.Parallel()
		f := newCaptureFixture(t)
		deny(t, f, "document")
		f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space}, "NOT_FOUND")
	})
	t.Run("a bound asset denied under a readable post fails the capture, nothing written or read", func(t *testing.T) {
		t.Parallel()
		f := newCaptureFixture(t)
		capturer := newCapturer(t, f)
		deny(t, f, "document") // a bound asset's READ is its owner document's: the asset is denied with it
		var post, asset bool
		as := app.WithActor(t.Context(), app.ActorContext{Requester: capturer, Effective: capturer})
		require.NoError(t, pgscope.New(f.pool).Read(as, time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
			return view.QueryRow(ctx, `SELECT (SELECT COALESCE(bool_or(v.allowed),false) FROM authz_evaluate(ARRAY[ROW($1::uuid,'READ')::authz_demand],false) v),
 (SELECT COALESCE(bool_or(a.can_read),false) FROM file_read_set(bound_actor(),ARRAY[$2::uuid]) a)`, f.post, f.asset).Scan(&post, &asset)
		}))
		require.True(t, post, "the post is readable")
		require.False(t, asset, "its document's bound asset is not")
		f.refusedCapture(t, capturer, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space}, "NOT_FOUND")
		f.files.mu.Lock()
		defer f.files.mu.Unlock()
		require.Empty(t, f.files.read, "no byte is read")
	})
}

// TestTemplateCaptureDocumentRechecks: the write rechecks each observed document; one deleted or changed in type
// since the observation, or one whose content it never pinned, fails the capture NOT_FOUND, one it never saw is a CONFLICT,
// and each writes nothing; an unnamed template is refused before reading, a template handle is unique.
func TestTemplateCaptureDocumentRechecks(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	space := map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space}
	refusedBetween := func(name, code string, removed int, change string, args ...any) { // removed: entities the change itself deletes
		t.Helper()
		templates, rows := f.count(t, `SELECT count(*) FROM template`), f.rows(t)
		result := f.betweenPhases(t, space, change, args...)
		require.Equal(t, []string{code}, result.Codes, "%s: %v", name, result.Messages)
		require.Equal(t, templates, f.count(t, `SELECT count(*) FROM template`), name)
		rows[0] -= removed
		require.Equal(t, rows, f.rows(t), "%s writes nothing", name)
	}
	refusedBetween("a captured document whose type changed", "NOT_FOUND", 0, `UPDATE document SET doc_type='office_sheet' WHERE id=$1`, f.office)
	_, err := f.pool.Exec(t.Context(), `UPDATE document SET doc_type='office_text' WHERE id=$1`, f.office)
	require.NoError(t, err)
	refusedBetween("a captured document deleted", "NOT_FOUND", 1, `WITH released AS (DELETE FROM file WHERE owner_entity_id=$1)
 DELETE FROM entity WHERE id=$1`, f.office)
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space, "about": map[string]any{"displayName": ""}}, "VALIDATION")

	// an observed-empty Yjs document is copied empty; content saved into it before the write was never pinned
	empty := f.document(t, f.documentPost(t, f.space), "Empty board", "excalidraw", "content")
	captured := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space, "handle": "captured-once"})
	require.Empty(t, captured.Codes, captured.Messages)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_subtree($1) x JOIN document d ON d.id=x.id JOIN profile p ON p.entity_id=d.id
 WHERE p.display_name='Empty board' AND d.content_file_id IS NULL`, captured.ID), "copied empty")
	f.refusedCapture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space, "handle": "captured-once"}, "CONFLICT")
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_bucket($1)`, empty).Scan(&bucket))
	late, err := f.files.store(t.Context(), bucket, f.admin, nil, "late.yjs", "application/octet-stream", f.files.blobs[f.boardHash])
	require.NoError(t, err)
	refusedBetween("content saved into an observed-empty Yjs document", "NOT_FOUND", 0, `WITH attached AS (UPDATE file SET owner_entity_id=$1,
 attachment_state='attached' WHERE id=$2) UPDATE document SET content_file_id=$2 WHERE id=$1`, empty, late)

	// a blob the File container cannot read fails the capture at its staging
	f.files.mu.Lock()
	content := f.files.blobs[f.boardHash]
	delete(f.files.blobs, f.boardHash)
	f.files.mu.Unlock()
	f.refusedCapture(t, f.admin, space, "NOT_FOUND")
	f.files.mu.Lock()
	f.files.blobs[f.boardHash] = content
	f.files.mu.Unlock()

	// a subspace document post with a response default but no content document: its copy is not ready, so the capture
	// fails TEMPLATE_NOT_READY in the subspace's copy and nothing is written
	incomplete := f.document(t, f.documentPost(t, f.sub), "Default only", "office_text", "response_default")
	f.refusedCapture(t, f.admin, space, "TEMPLATE_NOT_READY")
	_, err = f.pool.Exec(t.Context(), `DELETE FROM entity WHERE id=$1`, incomplete)
	require.NoError(t, err)
	refusedBetween("a document added to a captured post", "CONFLICT", -1, `INSERT INTO document(id,doc_type,role,content_version)
 SELECT create_entity_with_profile('document',$1,NULL,'Late default',NULL,NULL,$2,'office_text'),'office_text','response_default',1`, f.post, f.admin)
}

// TestTemplateCaptureNeedsTheFileContainer: a Yjs document is copied only from bytes the File container
// serves. A core without it (no FILE_INTERNAL_URL) refuses the capture and a createSpace from a captured template
// UNAVAILABLE, as does a creation without a document service (the seed's, bootstrap.go:64); a captured blob it cannot
// read fails the createSpace NOT_FOUND; none of them writes anything.
func TestTemplateCaptureNeedsTheFileContainer(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	space := map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space}
	captured := f.capture(t, f.admin, space)
	require.Empty(t, captured.Codes, captured.Messages)
	from := map[string]any{"parent": f.space.String(), "template": captured.ID.String(), "blueprint": blueprint("From a capture", nil)}
	served := f.handler
	f.handler = f.serve(&app.DocumentService{Tx: f.store})
	f.refusedCapture(t, f.admin, space, "UNAVAILABLE")
	f.refused(t, f.admin, from, "UNAVAILABLE")
	f.handler = f.serve(nil)
	f.refused(t, f.admin, from, "UNAVAILABLE")
	f.handler = served
	_, _, hash := f.bodyDocument(t, captured.ID, "Board")
	f.files.mu.Lock()
	delete(f.files.blobs, [sha256.Size]byte(hash))
	f.files.mu.Unlock()
	f.refused(t, f.admin, from, "NOT_FOUND")
}

// graphql answers document for the admin over HTTP.
func (f *captureFixture) graphql(t *testing.T, document string, variables map[string]any) gqlAnswer {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})))
	}))
	defer server.Close()
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var answer gqlAnswer
	require.NoError(t, json.NewDecoder(response.Body).Decode(&answer))
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	return answer
}

// TestTemplateCaptureKeepsTagLabels: a post's tags in its own vocabulary (a blueprint's choice set and labels, where the
// importer puts every legacy tagset, cmd/importer/about/children_write.sql:25-36) and in the platform's (a blueprint's
// global label, of a value updatePost minted there) survive a callout and a space capture, a callout created from the
// callout template and a subspace created from the space template, each copy's own value labelled in its own copied
// vocabulary (legacy copies tagsets as values, input.creator.service.ts:789-796).
func TestTemplateCaptureKeepsTagLabels(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	stage := f.text(t, `SELECT c.id::text FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1`, f.sub)
	const create = `mutation($input: CreatePostInput!) { createPost(input: $input) { node { id } } }`
	var created struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	f.graphql(t, `mutation($id: UUID!) { updatePost(id: $id, tags: ["Platform tag"]) { node { id } } }`, map[string]any{"id": f.post})
	require.NoError(t, json.Unmarshal(f.graphql(t, create, map[string]any{"input": map[string]any{"parent": f.sub, "stage": stage,
		"blueprint": map[string]any{"v": 1, "root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil, "type": "post",
			"data": map[string]any{"content_kind": "text", "settings": map[string]any{}, "response_policy": map[string]any{}}, "attributes": []any{},
			"profile": map[string]any{"display_name": "Tagged post"}}},
			"choiceSets": []any{map[string]any{"key": "tags", "owner": "post", "type": "core.tags", "name": "default", "settings": map[string]any{},
				"values": []any{map[string]any{"key": "own", "value": "Own tag", "sort_order": 0, "settings": map[string]any{}}}}},
			"labels": []any{map[string]any{"owner": "post", "value": "own", "sort_order": 0}, map[string]any{"owner": "post",
				"type": "core.tags", "name": "default", "value_text": "Platform tag", "sort_order": 1}}, "references": []any{}, "links": []any{},
			"defaults": []any{}, "files": []any{}, "assets": map[string]any{}, "artifacts": map[string]any{},
			"bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}}}}}).Data, &created))
	source := created.CreatePost.Node.ID

	want := []string{"own:Own tag", "platform:Platform tag"}
	// tagged reads every post's tags under root over GraphQL, each value with the vocabulary its label is in
	tagged := func(root uuid.UUID, depth int) map[uuid.UUID][]string {
		t.Helper()
		var page struct {
			Subtree struct {
				Edges []struct {
					Node struct {
						ID   uuid.UUID
						Tags []string
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(f.graphql(t, `query($root: UUID!, $depth: Int!) { subtree(root: $root, includeRoot: true,
 maxDepth: $depth, types: ["post"]) { edges { node { id ... on Post { tags } } } } }`, map[string]any{"root": root, "depth": depth}).Data, &page))
		posts := map[uuid.UUID][]string{}
		for _, edge := range page.Subtree.Edges {
			var vocabularies []string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT ARRAY(SELECT CASE WHEN cs.owner_entity_id=l.entity_id THEN 'own'
 WHEN cs.owner_entity_id IS NULL OR cs.owner_entity_id=platform_id() THEN 'platform' ELSE 'foreign' END||':'||c.value
 FROM label l JOIN choice c ON c.id=l.value_id JOIN choice_set cs ON cs.id=c.choice_set_id WHERE l.entity_id=$1 ORDER BY 1)`,
				edge.Node.ID).Scan(&vocabularies))
			values := make([]string, len(vocabularies))
			for i, labelled := range vocabularies {
				_, values[i], _ = strings.Cut(labelled, ":")
			}
			require.ElementsMatch(t, values, edge.Node.Tags, "every label is served as a tag")
			posts[edge.Node.ID] = vocabularies
		}
		return posts
	}
	require.Equal(t, map[uuid.UUID][]string{source: want}, tagged(source, 0), "the source")

	// a callout captured, then a callout created from its template
	callout := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "POST", "source": source})
	require.Empty(t, callout.Codes, callout.Messages)
	body := tagged(callout.ID, 1)
	require.Len(t, body, 1)
	for _, tags := range body {
		assert.Equal(t, want, tags, "the callout template's post")
	}
	require.NoError(t, json.Unmarshal(f.graphql(t, create, map[string]any{"input": map[string]any{"parent": f.sub, "stage": stage,
		"template": callout.ID, "blueprint": map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil,
			"profile": map[string]any{"display_name": "From the callout template"}}}}}}).Data, &created))
	assert.Equal(t, map[uuid.UUID][]string{created.CreatePost.Node.ID: want}, tagged(created.CreatePost.Node.ID, 0), "the callout from it")

	// the subspace with both posts captured, then a subspace created from its template
	space := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.sub})
	require.Empty(t, space.Codes, space.Messages)
	instance := f.create(t, f.admin, map[string]any{"parent": f.space.String(), "template": space.ID.String(), "blueprint": blueprint("Tagged copy", nil)})
	require.Empty(t, instance.Errors)
	for name, root := range map[string]uuid.UUID{"the space template's posts": space.ID, "the subspace's posts": instance.Data.CreateSpace.Node.ID} {
		posts := tagged(root, 2)
		require.Len(t, posts, 2, name)
		for _, tags := range posts {
			assert.Equal(t, want, tags, name)
		}
	}
}
