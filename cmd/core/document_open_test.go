package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// statusMalformed and statusIncomplete make the fake answer 200 with an unreadable or an incomplete token body.
const (
	statusMalformed  = 1001
	statusIncomplete = 1002
)

// fakeFileContainer is the file container's internal h2c listener as core calls it: the moved wopi-service's token issue and
// health, answering the status the test sets.
type fakeFileContainer struct {
	mu           sync.Mutex
	status       int
	healthy      bool
	healthProbes int
	issued       []map[string]any
}

func (f *fakeFileContainer) set(status int, healthy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.healthy = status, healthy
}

func (f *fakeFileContainer) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.issued...)
}

func (f *fakeFileContainer) healthRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healthProbes
}

func (f *fakeFileContainer) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		require.Equal(t, 2, r.ProtoMajor, "core speaks h2c to the file container")
		switch r.Method + " " + r.URL.Path {
		case "GET /internal/wopi/health":
			f.healthProbes++
			if !f.healthy {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "POST /internal/wopi/token":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			f.issued = append(f.issued, body)
			switch f.status {
			case http.StatusOK:
			case statusMalformed:
				_, _ = w.Write([]byte("{"))
				return
			case statusIncomplete:
				_, _ = w.Write([]byte(`{"accessToken":"t","accessTokenTTL":0}`))
				return
			default:
				w.WriteHeader(f.status)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "wopi-token", "accessTokenTTL": int64(1893456000000),
				"wopiSrc": "https://files.example/wopi/files/" + body["documentId"].(string), "editorUrl": "https://office.example/edit?WOPISrc=x"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

// documentFixture is core's served GraphQL handler, composed by buildSpacesServices from the environment the test set, over
// a private space with an admin, a member and an outsider, an office document with its content file, an office document
// without one, a memo and a whiteboard.
type documentFixture struct {
	pool, serving                                            *pgxpool.Pool
	served                                                   http.Handler
	documents                                                *app.DocumentService
	coreActor                                                uuid.UUID
	admin, member, outsider                                  uuid.UUID
	office, empty, whiteboard, officePost, memoPost, content uuid.UUID
	publicBoard, memo, space                                 uuid.UUID
	store                                                    *postgres.Store
	services                                                 *spacesServices
}

type openedSession struct {
	Kind, EditorURL, Token string
	ExpiresAt              time.Time
	EditDeniedReason       *string
}

func newDocumentFixture(t *testing.T, tracers ...pgx.QueryTracer) *documentFixture {
	return documentFixtureWithSQLStats(t, false, tracers...)
}

func documentFixtureWithSQLStats(t *testing.T, stats bool, tracers ...pgx.QueryTracer) *documentFixture {
	t.Helper()
	return documentFixtureWithPool(t, testkit.RegistryDatabase(t), stats, tracers...)
}

func documentFixtureWithPool(t *testing.T, pool *pgxpool.Pool, stats bool, tracers ...pgx.QueryTracer) *documentFixture {
	t.Helper()
	serving := pool
	if stats || len(tracers) > 0 {
		cfg := pool.Config().Copy()
		cfg.ConnConfig.Tracer = postgres.SQLTracer{}
		if len(tracers) > 0 {
			cfg.ConnConfig.Tracer = tracers[0]
			cfg.MaxConns = 1 // Keep the traced requests and their stats flush on the same backend.
		}
		cfg.AfterConnect = pgscope.PrepareConnection
		var err error
		serving, err = pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(serving.Close)
	}
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	cfg.Public.Boot.Storage.MaxFileSize = 1 << 20
	store := postgres.NewStore(pgscope.New(serving), cfg.Policy)
	services, err := buildSpacesServices(t.Context(), serving, store, cfg, zap.NewNop())
	require.NoError(t, err)
	f := &documentFixture{pool: pool, serving: serving, documents: services.Document, coreActor: services.CoreServiceActor, content: uuid.New(),
		store: store, services: services}
	users := make([]uuid.UUID, 3)
	var space, public uuid.UUID
	hash := sha256.Sum256([]byte("opened office document " + uuid.NewString()))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for i := range users {
			name := "opener-" + uuid.NewString()
			if err := tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Do','Cument','Doc Opener')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&users[i]); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Documents','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "documents-"+uuid.NewString(), users[0]).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Open documents','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "open-documents-"+uuid.NewString(), users[0]).Scan(&public); err != nil {
			return err
		}
		for _, statement := range []struct {
			sql  string
			args func() []any
			into *uuid.UUID
		}{
			{`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, func() []any { return []any{users[1], space} }, nil},
			{`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by) SELECT $1,id,'{"language":"de"}',$1
 FROM attribute_type WHERE namespace='core' AND name='user_settings' AND kind='setting'
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=entity_attribute.value||'{"language":"de"}'`, func() []any { return []any{users[1]} }, nil},
			{`INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,'office-post','Office post',NULL,NULL,$2),'document' RETURNING id`, func() []any { return []any{space, users[0]} }, &f.officePost},
			{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Plan',NULL,NULL,$2,'office_text'),'office_text','content' RETURNING id`, func() []any { return []any{f.officePost, users[0]} }, &f.office},
			{`SET LOCAL session_replication_role=replica`, nil, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true)`, func() []any { return []any{hash[:]} }, nil},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'application/vnd.openxmlformats-officedocument.wordprocessingml.document',1,'plan.docx',
 '{"format":"application/vnd.openxmlformats-officedocument.wordprocessingml.document","format_version":1}',$4,'attached')`, func() []any { return []any{f.content, f.office, hash[:], users[0]} }, nil},
			{`UPDATE document SET content_file_id=$1 WHERE id=$2`, func() []any { return []any{f.content, f.office} }, nil},
			{`SET LOCAL session_replication_role=origin`, nil, nil},
			{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Empty sheet',NULL,NULL,$2,'office_sheet'),'office_sheet','standalone' RETURNING id`, func() []any { return []any{space, users[0]} }, &f.empty},
			{`INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,'memo-post','Memo post',NULL,NULL,$2),'document' RETURNING id`, func() []any { return []any{space, users[0]} }, &f.memoPost},
			{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Memo',NULL,NULL,$2,'richtext'),'richtext','content' RETURNING id`, func() []any { return []any{f.memoPost, users[0]} }, &f.memo},
			{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Board',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone' RETURNING id`, func() []any { return []any{space, users[0]} }, &f.whiteboard},
			{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Open board',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone' RETURNING id`, func() []any { return []any{public, users[0]} }, &f.publicBoard},
		} {
			var args []any
			if statement.args != nil {
				args = statement.args()
			}
			var err error
			if statement.into != nil {
				err = tx.QueryRow(t.Context(), statement.sql, args...).Scan(statement.into)
			} else {
				_, err = tx.Exec(t.Context(), statement.sql, args...)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}))
	f.admin, f.member, f.outsider, f.space = users[0], users[1], users[2], space
	f.served = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg},
		Directives: resolver.Directives()}), stats, false)
	return f
}

func (f *documentFixture) call(t *testing.T, actor uuid.UUID, query string, variables map[string]any, into any) []string {
	t.Helper()
	response := f.graphql(t, t.Context(), actor, query, variables)
	var result struct {
		Data   json.RawMessage
		Errors []struct{ Extensions struct{ Code string } }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	if len(result.Data) > 0 && string(result.Data) != "null" {
		require.NoError(t, json.Unmarshal(result.Data, into), response.Body.String())
	}
	codes := make([]string, 0, len(result.Errors))
	for _, e := range result.Errors {
		codes = append(codes, e.Extensions.Code)
	}
	return codes
}

func (f *documentFixture) graphql(t *testing.T, ctx context.Context, actor uuid.UUID, query string, variables map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	caller := app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == entity.AnonymousActorID}
	f.served.ServeHTTP(response, request.WithContext(app.WithActor(ctx, caller)))
	return response
}

func (f *documentFixture) open(t *testing.T, actor, document uuid.UUID) (openedSession, []string) {
	t.Helper()
	var data struct{ OpenDocument *openedSession }
	codes := f.call(t, actor, `mutation($id:UUID!){openDocument(id:$id){kind editorUrl token expiresAt editDeniedReason}}`, map[string]any{"id": document}, &data)
	if data.OpenDocument == nil {
		return openedSession{}, codes
	}
	return *data.OpenDocument, codes
}

// available reads a post's content document's saveServiceAvailable, as a client reads the document it shows.
func (f *documentFixture) available(t *testing.T, actor, post uuid.UUID) (*bool, []string) {
	t.Helper()
	var data struct {
		Node *struct {
			Content *struct {
				Document *struct{ SaveServiceAvailable *bool }
			}
		}
	}
	codes := f.call(t, actor, `query($id:UUID!){node(id:$id){id ... on Post{content{... on DocumentContent{document{id saveServiceAvailable}}}}}}`,
		map[string]any{"id": post}, &data)
	if data.Node == nil || data.Node.Content == nil || data.Node.Content.Document == nil {
		return nil, codes
	}
	return data.Node.Content.Document.SaveServiceAvailable, codes
}

// configureCollab gives core a collab session signer and answers its public key.
func configureCollab(t *testing.T) ed25519.PublicKey {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	for name, value := range map[string]string{"COLLAB_PUBLIC_BASE_URL": "https://collab.example/documents", "COLLAB_SESSION_TTL": "2m",
		"COLLAB_SESSION_KEY_ID": "collab-test", "COLLAB_SESSION_SIGNING_KEY": base64.StdEncoding.EncodeToString(private)} {
		t.Setenv(name, value)
	}
	return public
}

// collabRole is the role a collab session token grants.
func collabRole(t *testing.T, public ed25519.PublicKey, token string) string {
	t.Helper()
	verifier, err := httpadapter.NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab-test": public})
	require.NoError(t, err)
	claims, err := verifier.VerifyCollab(t.Context(), token, time.Now())
	require.NoError(t, err)
	return claims.Role
}

// documentTestConfig loads Core's configuration from the settings TestMain gave the process. It sets one for the
// test only where an earlier step of the test changed it. Search is off: search tests configure their own services.
func documentTestConfig(t *testing.T) (*config.Config, error) {
	t.Helper()
	for name, value := range documentTestSettings {
		if current, set := os.LookupEnv(name); !set || current != value {
			t.Setenv(name, value)
		}
	}
	cfg, err := config.LoadCore()
	if err != nil {
		return nil, err
	}
	cfg.Search = nil
	return cfg, nil
}

// unsetDocumentOpen takes away the file container and the collab signer a step of the test configured. TestMain
// leaves the process without them.
func unsetDocumentOpen(t *testing.T) {
	for _, name := range documentOpenSettings {
		if os.Getenv(name) != "" {
			t.Setenv(name, "")
		}
	}
}

// TestOpenDocumentIsServedForWOPIAndCollabDocuments drives openDocument and Document.saveServiceAvailable over core's served
// GraphQL handler with core's composition: a WOPI document's session is the file container's token passed through for the
// stated actor with its name and language (legacy collaboraEditorUrl), each container refusal keeps its meaning, a collab
// document's session is core's signed token with the reader's role, and a reader without READ gets NOT_FOUND.
// Covers WOPI and collab availability without minting a session.
func TestDocumentCreatorIsServedOnStandaloneAndPostDocument(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	type document struct {
		CreatedBy *struct {
			ID    uuid.UUID
			About *struct{ DisplayName string }
		}
	}
	tests := []struct {
		id    uuid.UUID
		query string
	}{
		{f.whiteboard, `query($id:UUID!){node(id:$id){... on Document{createdBy{id about{displayName}}}}}`},
		{f.memoPost, `query($id:UUID!){node(id:$id){... on Post{content{... on DocumentContent{document{createdBy{id about{displayName}}}}}}}}`},
	}
	for i, c := range tests {
		var data struct {
			Node *struct {
				document
				Content *struct{ Document *document }
			}
		}
		require.Empty(t, f.call(t, f.member, c.query, map[string]any{"id": c.id}, &data))
		require.NotNil(t, data.Node)
		got := data.Node.document
		if i == 1 {
			require.NotNil(t, data.Node.Content)
			require.NotNil(t, data.Node.Content.Document)
			got = *data.Node.Content.Document
		}
		require.NotNil(t, got.CreatedBy)
		require.Equal(t, f.admin, got.CreatedBy.ID)
		require.NotNil(t, got.CreatedBy.About)
		require.Equal(t, "Doc Opener", got.CreatedBy.About.DisplayName)
	}
	// System-created documents can name the platform, which has no Actor face.
	_, err := f.pool.Exec(t.Context(), `UPDATE entity SET created_by=platform_id() WHERE id=$1`, f.whiteboard)
	require.NoError(t, err)
	var unowned struct{ Node *document }
	require.Empty(t, f.call(t, f.member, tests[0].query, map[string]any{"id": f.whiteboard}, &unowned))
	require.NotNil(t, unowned.Node)
	require.Nil(t, unowned.Node.CreatedBy)
}

func TestDocumentPreviewSettingsOfferARenderAfterCommit(t *testing.T) {
	// Serial: sets the environment for the test.
	var pool *pgxpool.Pool
	observed, release := make(chan string, 1), make(chan struct{})
	defer close(release)
	service := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/documents/"), "/missing-preview"))
		if err != nil || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var mode string
		var cleared bool
		err = pool.QueryRow(r.Context(), `SELECT value->>'mode',(SELECT preview_file_id IS NULL FROM document WHERE id=$1)
FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='preview_settings'`, id).Scan(&mode, &cleared)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		observed <- fmt.Sprintf("%s cleared=%t", mode, cleared)
		<-release // a slow collaboration service: updateDocument must not wait for it
		w.WriteHeader(http.StatusAccepted)
	}))
	service.Config.Protocols = new(http.Protocols)
	service.Config.Protocols.SetUnencryptedHTTP2(true)
	service.Start()
	t.Cleanup(service.Close)
	t.Setenv("COLLAB_EDIT_URL", service.URL)
	f := newDocumentFixture(t)
	pool = f.pool

	type previewSettings struct {
		Mode        string
		Coordinates *struct{ X, Y, Width, Height float64 }
	}
	var read struct {
		Node struct{ PreviewSettings previewSettings }
	}
	const query = `query($id:UUID!){node(id:$id){... on Document{previewSettings{mode coordinates{x y width height}}}}}`
	require.Empty(t, f.call(t, f.member, query, map[string]any{"id": f.whiteboard}, &read))
	require.Equal(t, previewSettings{Mode: "AUTO"}, read.Node.PreviewSettings)

	const update = `mutation($id:UUID!,$settings:JSON!){updateDocument(id:$id,settings:$settings){previewSettings{mode coordinates{x y width height}}}}`
	var data struct {
		UpdateDocument struct{ PreviewSettings previewSettings }
	}
	settings := map[string]any{"id": f.whiteboard, "settings": map[string]any{"previewSettings": map[string]any{
		"mode": "fixed", "coordinates": map[string]float64{"x": 10, "y": 20, "width": 150, "height": 60.5},
	}}}
	drawn, err := f.pool.Exec(t.Context(), `UPDATE document SET preview_file_id=(SELECT id FROM file ORDER BY id LIMIT 1) WHERE id=$1`, f.whiteboard)
	require.NoError(t, err)
	require.EqualValues(t, 1, drawn.RowsAffected()) // a drawn preview
	require.NotEmpty(t, f.call(t, f.outsider, update, settings, &data))
	require.Empty(t, observed)
	var kept bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT preview_file_id IS NOT NULL FROM document WHERE id=$1`, f.whiteboard).Scan(&kept))
	require.True(t, kept, "a refused settings change keeps the preview")
	started := time.Now()
	require.Empty(t, f.call(t, f.admin, update, settings, &data))
	require.Less(t, time.Since(started), 6*time.Second, "updateDocument waited for the held offer (client timeout 12s)")
	select {
	case got := <-observed:
		require.Equal(t, "fixed cleared=true", got) // offered after the settings and the detached preview committed
	case <-time.After(5 * time.Second):
		t.Fatal("no preview offer after the settings change")
	}
	want := previewSettings{Mode: "FIXED", Coordinates: &struct{ X, Y, Width, Height float64 }{10, 20, 150, 60.5}}
	require.Equal(t, want, data.UpdateDocument.PreviewSettings)
	require.Empty(t, f.call(t, f.member, query, map[string]any{"id": f.whiteboard}, &read))
	require.Equal(t, want, read.Node.PreviewSettings)
}

func TestOpenDocumentIsServedForWOPIAndCollabDocuments(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	container := &fakeFileContainer{status: http.StatusOK, healthy: true}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	public := configureCollab(t)
	f := newDocumentFixture(t)

	_, codes := f.open(t, f.outsider, f.office)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a reader without READ learns nothing")
	require.Empty(t, container.requests(), "no token is asked for without READ")
	_, codes = f.open(t, f.admin, f.empty)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a WOPI document without content has nothing to edit")

	_, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'admins')::public.authz_scalar
 WHERE entity_id=$1 AND fact_id='content_update'`, f.office)
	require.NoError(t, err, "the office document is restricted to admins, so the member reads it without editing")
	opened, codes := f.open(t, f.member, f.office)
	require.Empty(t, codes)
	require.Equal(t, openedSession{Kind: "WOPI", EditorURL: "https://office.example/edit?WOPISrc=x", Token: "wopi-token",
		ExpiresAt: time.UnixMilli(1893456000000).UTC()}, opened, "the container's token, passed through; no denial reason is derived")
	require.Equal(t, map[string]any{"actor": f.member.String(), "documentId": f.content.String(), "actorName": "Doc Opener", "lang": "de", "editable": false},
		container.requests()[0], "the token is issued on the content file for the stated actor, with its name and own language")
	var facts int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='document.opened.v1' AND aggregate_id=$1
 AND payload->>'document_id'=$1::text AND payload->>'actor_id'=$2::text
 AND payload->'refs'=jsonb_build_object('actors',jsonb_build_array($2::text),'subjects',jsonb_build_array($1::text))`, f.office, f.member).Scan(&facts))
	require.Equal(t, 1, facts, "the open is recorded as document.opened.v1 for the actor")
	_, codes = f.open(t, f.admin, f.office)
	require.Empty(t, codes)
	require.Equal(t, "en", container.requests()[1]["lang"], "an actor without a language setting gets the platform default")
	require.Equal(t, true, container.requests()[1]["editable"], "the editor mode carries the admitted UPDATE_CONTENT result")

	for status, code := range map[int]string{http.StatusForbidden: "FORBIDDEN", http.StatusNotFound: "NOT_FOUND",
		http.StatusUnprocessableEntity: "UNSUPPORTED_DOCUMENT_SESSION", http.StatusServiceUnavailable: "UNAVAILABLE",
		http.StatusInternalServerError: "INTERNAL", statusMalformed: "INTERNAL", statusIncomplete: "INTERNAL"} {
		container.set(status, true)
		_, codes := f.open(t, f.admin, f.office)
		require.Equal(t, []string{code}, codes, "file container answer %d", status)
	}
	container.set(http.StatusOK, true)

	verifier, err := httpadapter.NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab-test": public})
	require.NoError(t, err)
	for actor, role := range map[uuid.UUID]string{f.admin: "edit", f.member: "view"} {
		opened, codes := f.open(t, actor, f.whiteboard)
		require.Empty(t, codes)
		require.Equal(t, "COLLAB", opened.Kind)
		require.Equal(t, "https://collab.example/documents/"+f.whiteboard.String(), opened.EditorURL)
		claims, err := verifier.VerifyCollab(t.Context(), opened.Token, time.Now())
		require.NoError(t, err)
		require.Equal(t, app.CollabClaims{Document: f.whiteboard, Requester: actor, Effective: actor, Role: role,
			Operation:         map[string]app.FileOperation{"edit": app.FileOperationUpdateContent, "view": app.FileOperationRead}[role],
			OperationResource: f.whiteboard, Room: app.CollabRoom{Mode: "single", Reason: "MULTI_USER_NOT_ENTITLED"}, ExpiresAt: claims.ExpiresAt}, claims,
			"a space without the whiteboard multi-user flag opens single-user rooms")
		require.WithinDuration(t, time.Now().Add(2*time.Minute), opened.ExpiresAt, 5*time.Second)
		require.Nil(t, opened.EditDeniedReason)
	}
	room := func(actor, document uuid.UUID) app.CollabRoom {
		opened, codes := f.open(t, actor, document)
		require.Empty(t, codes)
		claims, err := verifier.VerifyCollab(t.Context(), opened.Token, time.Now())
		require.NoError(t, err)
		return claims.Room
	}
	_, err = f.pool.Exec(t.Context(), `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-whiteboard-multi-user' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "multi-"+uuid.NewString(), f.space)
	require.NoError(t, err)
	require.Equal(t, app.CollabRoom{Mode: "multi"}, room(f.admin, f.whiteboard), "the whiteboard flag makes its rooms multi-user")
	require.Equal(t, app.CollabRoom{Mode: "single", Reason: "MULTI_USER_NOT_ENTITLED"}, room(f.admin, f.memo),
		"a memo needs the memo flag (legacy memo.service.ts:492)")
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()+interval '1 hour' WHERE id=$1`, f.whiteboard)
	require.NoError(t, err)
	_, codes = f.open(t, f.admin, f.whiteboard)
	require.Empty(t, codes)
	var renewed bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT draft_expires_at BETWEEN now()+interval '7 days'-interval '1 minute'
 AND now()+interval '7 days' FROM document WHERE id=$1`, f.whiteboard).Scan(&renewed))
	require.True(t, renewed, "the creator's open renews the draft to now plus documents/draft_ttl (P7D)")
	_, codes = f.open(t, f.outsider, f.whiteboard)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='document.opened.v1' AND aggregate_id IN ($1,$2)`,
		f.whiteboard, f.office).Scan(&facts))
	require.Equal(t, 2, facts, "a collab open records no fact, as legacy; refused WOPI opens record none either")
	_, codes = f.open(t, f.admin, uuid.New())
	require.Equal(t, []string{"NOT_FOUND"}, codes, "an unknown document")
	opened, codes = f.open(t, entity.AnonymousActorID, f.publicBoard)
	require.Empty(t, codes)
	require.Equal(t, "view", collabRole(t, public, opened.Token), "an anonymous reader of a public board views it")

	value, codes := f.available(t, f.member, f.officePost)
	require.Empty(t, codes)
	require.Equal(t, ptr(true), value)
	container.set(http.StatusOK, false)
	value, codes = f.available(t, f.member, f.officePost)
	require.Empty(t, codes)
	require.Equal(t, ptr(false), value, "an unhealthy save path is unavailable")
	value, codes = f.available(t, f.member, f.memoPost)
	require.Empty(t, codes)
	require.Nil(t, value, "a collab document has no save-service probe")
	require.Equal(t, 2, container.healthRequests())
	require.Len(t, container.requests(), 9, "the availability read issues no token")
	// TestOpenDocumentForwardsAGuestsOwnName: a guest reader's WOPI token carries the guest's own name, as legacy forwarded the
	// guest name to the editor (collabora.document.resolver.queries.ts:115-119).
	t.Run("a guest opens under their own name", func(t *testing.T) {
		container.set(http.StatusOK, true)
		var guest, document uuid.UUID
		file, hash := uuid.New(), sha256.Sum256([]byte("public office "+uuid.NewString()))
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(t.Context(), `SELECT create_guest_graph('Visiting Reviewer',$1,now()+interval '1 day')`, uuid.NewString()).Scan(&guest); err != nil {
				return err
			}
			if err := tx.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',
	 (SELECT parent_id FROM entity WHERE id=$1),NULL,'Public plan',NULL,NULL,$2,'office_text'),'office_text','standalone' RETURNING id`,
				f.publicBoard, f.admin).Scan(&document); err != nil {
				return err
			}
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{`SET LOCAL session_replication_role=replica`, nil},
				{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true)`, []any{hash[:]}},
				{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
	 VALUES($1,$2,$3,'text/plain',1,'plan.txt','{"format":"text/plain","format_version":1}',$4,'attached')`, []any{file, document, hash[:], f.admin}},
				{`UPDATE document SET content_file_id=$1 WHERE id=$2`, []any{file, document}},
			} {
				if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
					return err
				}
			}
			return nil
		}))
		_, codes := f.open(t, guest, document)
		require.Empty(t, codes)
		requests := container.requests()
		require.Equal(t, "Visiting Reviewer", requests[len(requests)-1]["actorName"])
	})
}

// TestOpenDocumentFailsClosedWithoutItsServices: an unconfigured file container or collab signer opens nothing and an
// unreachable save path is not available.
func TestOpenDocumentFailsClosedWithoutItsServices(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	t.Setenv("FILE_INTERNAL_URL", "https://file.example")
	_, err := documentTestConfig(t)
	require.ErrorContains(t, err, "FILE_INTERNAL_URL", "core does not start on a malformed file container origin")
	t.Setenv("FILE_INTERNAL_URL", "")
	f := newDocumentFixture(t)
	for _, document := range []uuid.UUID{f.office, f.whiteboard} {
		_, codes := f.open(t, f.admin, document)
		require.Equal(t, []string{"UNAVAILABLE"}, codes)
	}
	value, codes := f.available(t, f.admin, f.officePost)
	require.Empty(t, codes)
	require.Equal(t, ptr(false), value)

	listener := httptest.NewServer(http.NotFoundHandler())
	unreachable := listener.URL
	listener.Close()
	t.Setenv("FILE_INTERNAL_URL", unreachable)
	f = newDocumentFixture(t)
	_, codes = f.open(t, f.admin, f.office)
	require.Equal(t, []string{"UNAVAILABLE"}, codes, "an unreachable file container")
	value, codes = f.available(t, f.admin, f.officePost)
	require.Empty(t, codes)
	require.Equal(t, ptr(false), value)
}

func ptr[T any](v T) *T { return &v }

// Covers lazy READ-gated availability with one probe per request.
func TestDocumentSaveAvailabilityBudget(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &fakeFileContainer{healthy: true}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := documentFixtureWithSQLStats(t, true)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Office '||n,NULL,NULL,$2,'office_text'),'office_text','standalone'
 FROM generate_series(1,6) n`, f.space, f.admin)
	require.NoError(t, err)

	const document = `query($root:UUID!,$first:Int!){
 subtree(root:$root,maxDepth:2,types:["document"],first:$first){
   edges{node{id ... on Document{saveServiceAvailable}}}
 }
}`

	measure := func(query string, first int, available *bool) (int, int) {
		t.Helper()
		before := files.healthRequests()
		raw, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": f.space, "first": first}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin}),
			http.MethodPost, "/graphql", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.served.ServeHTTP(w, req)
		var response fileAnswer
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.Empty(t, response.Errors, "%s", w.Body.String())
		var data struct {
			Subtree struct {
				Edges []struct {
					Node struct {
						ID                   uuid.UUID
						SaveServiceAvailable *bool
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(response.Data, &data))
		require.Len(t, data.Subtree.Edges, first)
		for _, edge := range data.Subtree.Edges {
			if edge.Node.ID == f.whiteboard || edge.Node.ID == f.memo {
				require.Nil(t, edge.Node.SaveServiceAvailable)
				continue
			}
			require.Equal(t, available, edge.Node.SaveServiceAvailable)
		}
		probes := files.healthRequests() - before
		t.Logf("document page %d: sql=%d controls=%d health=%d", first, response.Extensions.SQLQueries, response.Extensions.SQLControls, probes)
		return response.Extensions.SQLQueries, probes
	}
	healthy := true
	smallSQL, smallProbes := measure(document, 1, &healthy)
	healthy = false
	files.set(http.StatusOK, healthy)
	largeSQL, largeProbes := measure(document, 7, &healthy)
	require.Equal(t, 3, smallSQL)
	require.Equal(t, smallSQL, largeSQL)
	require.LessOrEqual(t, largeSQL, testkit.Budget(t, document).MaxSQL)
	require.Equal(t, 1, smallProbes)
	require.Equal(t, 1, largeProbes)

	// The omitted field has no editor probe.
	withoutHealth := strings.Replace(document, "saveServiceAvailable", "docType", 1)
	_, noProbes := measure(withoutHealth, 7, nil)
	require.Zero(t, noProbes)

	// A READ_META-only reader can see the document identity and receives the masked error for availability.
	grant, err := f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ_META',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='anonymous' ORDER BY c.id LIMIT 1`, f.office)
	require.NoError(t, err)
	require.EqualValues(t, 1, grant.RowsAffected())
	before := files.healthRequests()
	var denied struct{ Node *struct{ ID uuid.UUID } }
	codes := f.call(t, entity.AnonymousActorID, `query($id:UUID!){node(id:$id){id ... on Document{saveServiceAvailable}}}`,
		map[string]any{"id": f.office}, &denied)
	require.NotNil(t, denied.Node)
	require.Equal(t, f.office, denied.Node.ID)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	require.Equal(t, before, files.healthRequests())
}
