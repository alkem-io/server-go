package main

import (
	"context"
	"encoding/json"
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
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
	"github.com/alkem-io/server-go/internal/testkit"
)

type reportingCore struct {
	pool                    *pgxpool.Pool
	store                   *postgres.Store
	js                      jetstream.JetStream
	broker                  *natsadapter.Client
	bindings                []kind.Binding
	core                    uuid.UUID
	owner, external, office uuid.UUID
	documentOpened          kind.OutboxEvent
}

func newReportingCore(t *testing.T, ctx context.Context) (reportingCore, context.Context) {
	t.Helper()
	f := reportingCore{pool: testkit.RegistryDatabase(t), external: uuid.New()}
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
 FROM create_user_graph($1,'reporting-core@example.test','Report','Core','Report Core',$2) g`, "reporting-core-"+uuid.NewString()[:8], f.external).Scan(&f.owner, &account))
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: f.owner, Effective: f.owner}); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `WITH space AS (SELECT create_space_graph(platform_id(),$1,'Reporting space',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>$2,p_created_by=>$3) AS id),
 callout AS (INSERT INTO post(id,content_kind,response_kind,response_policy) SELECT create_entity_with_profile('post',space.id,NULL,'Callout',p_created_by=>$3),
 'text','document','{"allowed_document_types":["office_text"]}' FROM space RETURNING id),
 response AS (INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',callout.id,NULL,'Response',p_created_by=>$3),'document' FROM callout RETURNING id)
 INSERT INTO document(id,doc_type) SELECT create_entity_with_profile('document',response.id,NULL,'Notes',p_created_by=>$3,p_doc_type=>'office_text'),'office_text'
 FROM response RETURNING id`, "reporting-"+uuid.NewString()[:8], account, f.owner).Scan(&f.office)
	}))
	source := pgscope.New(f.pool)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	f.store = postgres.NewStore(source, config.DefaultCorePolicy())
	f.store.SetRegistry(registry)
	core, err := f.store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	f.documentOpened, err = app.DocumentOpened(f.office, f.owner)
	require.NoError(t, err)
	f.core = core
	f.startBroker(t, registry.Bindings)
	return f, app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
}

func (f *reportingCore) startBroker(t *testing.T, bindings []kind.Binding) {
	t.Helper()
	for _, binding := range bindings {
		if binding.Capability == reporting.Capability {
			f.bindings = append(f.bindings, binding)
		}
	}
	require.Len(t, f.bindings, 15)
	url := runtimeStartupNATS(t)
	f.broker = testBroker(t, url)
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	f.js, err = jetstream.New(conn)
	require.NoError(t, err)
}

func (f reportingCore) enqueue(t *testing.T, ctx context.Context) {
	t.Helper()
	require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{f.documentOpened})
	}))
}

func (f reportingCore) outbox(t *testing.T, url string) coreOutbox {
	t.Helper()
	var cfg *config.Reporting
	if url != "" {
		cfg = &config.Reporting{URL: url, APIKey: "test-key", Index: "contribution-events-phoenix-test", Environment: "test"}
	}
	handler, err := contributionReporting(f.store, cfg, f.core)
	require.NoError(t, err)
	registry := postgres.RegistryData{Bindings: f.bindings}
	if cfg == nil {
		registry.DisableOutboxBindings(reporting.Capability)
	}
	return coreOutbox{poll: fixtureOutboxPoll, bindings: registry.Bindings, deadLetters: f.store,
		handlers: map[string]app.ConsumerHandler{reporting.Capability: handler}, backoff: []time.Duration{50 * time.Millisecond}}
}

func TestReportingOffCreatesNoConsumer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f, ctx := newReportingCore(t, ctx)
	require.NoError(t, serveWithOutbox(ctx, f.store, f.outbox(t, ""), f.broker, zap.NewNop(), func(ctx context.Context) error {
		_, err := f.js.Consumer(ctx, natsadapter.StreamName, reporting.Capability)
		require.ErrorIs(t, err, jetstream.ErrConsumerNotFound)
		return nil
	}))
}

func TestReportingWritesEventTimeDocumentFromCore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f, ctx := newReportingCore(t, ctx)
	f.enqueue(t, ctx)
	relay := &app.RelayService{Store: f.store, Publisher: f.broker}
	_, err := relay.Run(ctx) // A retained publication predates the durable.
	require.NoError(t, err)
	f.enqueue(t, ctx)
	_, err = f.pool.Exec(ctx, `UPDATE profile SET display_name='Renamed' WHERE entity_id=$1`, f.office)
	require.NoError(t, err)
	var written atomic.Value
	var requests atomic.Int32
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		written.Store(string(body))
		w.WriteHeader(http.StatusConflict)
	}))
	defer es.Close()
	require.NoError(t, serveWithOutbox(ctx, f.store, f.outbox(t, es.URL), f.broker, zap.NewNop(), func(ctx context.Context) error {
		require.Eventually(t, func() bool { _, err := f.js.Consumer(ctx, natsadapter.StreamName, "reporting"); return err == nil }, 10*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			raw, _ := written.Load().(string)
			return raw != ""
		},
			10*time.Second, 10*time.Millisecond)
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(written.Load().(string)), &body))
		require.Equal(t, "Notes", body["name"])
		require.Equal(t, "COLLABORA_DOCUMENT_OPENED", body["type"])
		require.Equal(t, f.owner.String(), body["author"])
		require.Equal(t, int32(2), requests.Load(), "one new publication was retried and the retained one was skipped")
		return nil
	}))
}

type contributionWitness struct {
	Type, Name        string
	ID, Space, Author uuid.UUID
}

func assertContributionDocuments(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, want ...contributionWitness) {
	t.Helper()
	ctx := t.Context()
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	f := reportingCore{pool: pool, store: store, core: core}
	f.startBroker(t, registry.Bindings)
	received := make(chan contributionWitness, 64)
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got contributionWitness
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- got
		w.WriteHeader(http.StatusCreated)
	}))
	defer es.Close()
	ctx, cancel := context.WithTimeout(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}), 30*time.Second)
	defer cancel()
	require.NoError(t, serveWithOutbox(ctx, store, f.outbox(t, es.URL), f.broker, zap.NewNop(), func(ctx context.Context) error {
		remaining := make(map[string][]contributionWitness, len(want))
		for _, doc := range want {
			remaining[doc.Type] = append(remaining[doc.Type], doc)
		}
		for len(remaining) > 0 {
			select {
			case got := <-received:
				if expected, ok := remaining[got.Type]; ok {
					require.Equal(t, expected[0], got)
					if len(expected) == 1 {
						delete(remaining, got.Type)
					} else {
						remaining[got.Type] = expected[1:]
					}
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}))
}

func TestReportingSpaceOfficeAndGalleryThroughOutbox(t *testing.T) {
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := documentFixtureWithSQLStats(t, true)
	files.bind(t, f.pool)
	officeFlag(t, f)
	postControlsStage(t, f)
	ctx := t.Context()
	var data any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){updateSpace(id:$id,about:{displayName:"Edited space"}){id}}`,
		map[string]any{"id": f.space}, &data))
	callout := seedDocumentPost(t, f, f.space, `{"who":"members","accept_new":true,"allowed_document_types":["office_text","pdf"]}`)
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='draft_filter'`, callout)
	require.NoError(t, err)

	blankBlueprint := postControlsBlueprint("document", "Blank response", map[string]any{}, nil)
	blankBlueprint["nodes"] = append(blankBlueprint["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document", "attributes": []any{},
		"data":    map[string]any{"doc_type": "office_text", "engine": "wopi", "role": "content", "has_content": false},
		"profile": map[string]any{"display_name": "Blank notes"},
	})
	post, codes := postControlsCreate(t, f, f.member, callout, blankBlueprint)
	require.Empty(t, codes)
	var blank uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1`, post).Scan(&blank))

	pdf := f.uploaded(t, f.space, f.member, "application/pdf", "Uploaded notes.pdf")
	draft, codes := f.createDocument(t, f.member, map[string]any{"parent": f.space, "docType": "PDF", "draft": true, "draftPurpose": "CALLOUT_DRAFT", "file": pdf})
	require.Empty(t, codes)
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member,
		`mutation($id:UUID!){updateDocument(id:$id,about:{facets:[{namespace:"core",name:"office_draft_origin",value:"created"}]}){id}}`,
		map[string]any{"id": draft}, &data))
	var facts int
	countFacts := func(eventKind string, id uuid.UUID) int {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND aggregate_id=$2`, eventKind, id).Scan(&facts))
		return facts
	}
	require.Zero(t, countFacts(kind.OfficeCreated, draft))
	uploadedBlueprint := postControlsBlueprint("document", "Uploaded response", map[string]any{}, nil)
	uploadedBlueprint["nodes"] = append(uploadedBlueprint["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": draft,
	})
	_, codes = postControlsCreate(t, f, f.member, callout, uploadedBlueprint)
	require.Empty(t, codes)
	require.Equal(t, 1, countFacts(kind.OfficeCreated, draft))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
	 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='office_draft_origin'`, draft).Scan(&facts))
	require.Zero(t, facts, "successful adoption consumes the private origin")

	gallery, codes := postControlsCreate(t, f, f.admin, f.space, reportingGalleryBlueprint(t, f))
	require.Empty(t, codes)
	require.Equal(t, 1, countFacts(kind.GalleryImageAdded, gallery), "initial image counts and initial video does not")
	image := f.uploaded(t, gallery, f.admin, "image/png", "sun.png")
	attach := func(file uuid.UUID, order int) {
		t.Helper()
		require.Empty(t, f.call(t, f.admin, attachFileDocument, map[string]any{"owner": gallery, "file": file,
			"destination": "gallery", "name": "Sun", "sort": order, "ratio": 1.0}, &data))
	}
	attach(image, 1)
	var attached uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT file_id FROM gallery_item WHERE owner_entity_id=$1 AND display_name='Sun'`, gallery).Scan(&attached))
	attach(attached, 2)
	require.Equal(t, 2, countFacts(kind.GalleryImageAdded, gallery), "reordering creates no second contribution")
	_, err = f.pool.Exec(ctx, `UPDATE profile SET display_name='Changed after commit' WHERE entity_id=ANY($1)`, []uuid.UUID{f.space, blank, draft, gallery})
	require.NoError(t, err)
	assertContributionDocuments(t, f.pool, f.store,
		contributionWitness{"SPACE_CONTENT_EDITED", "Edited space", f.space, f.space, f.admin},
		contributionWitness{"COLLABORA_DOCUMENT_CREATED", "Blank notes", blank, f.space, f.member},
		contributionWitness{"COLLABORA_DOCUMENT_UPLOADED", "Uploaded notes", draft, f.space, f.member},
		contributionWitness{"MEDIA_GALLERY_CONTRIBUTION", "Media Gallery of Photos", gallery, f.space, f.admin},
		contributionWitness{"MEDIA_GALLERY_CONTRIBUTION", "Media Gallery of Photos", gallery, f.space, f.admin})
	assertReportedDocumentReadBudget(t, f, post, blank)
}

func reportingGalleryBlueprint(t *testing.T, f *documentFixture) map[string]any {
	t.Helper()
	blueprint := postControlsBlueprint("gallery", "Photos", map[string]any{}, nil)
	files := make([]any, 0, 2)
	for _, media := range []struct{ mime, name string }{{"image/png", "First image"}, {"video/mp4", "First video"}} {
		id := f.uploaded(t, f.space, f.admin, media.mime, media.name)
		var digest string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, id).Scan(&digest))
		blueprint["assets"].(map[string]any)[digest] = map[string]any{"digest": digest, "size": 3}
		blueprint["bindings"].(map[string]any)["assets"].(map[string]any)[digest] = "/api/files/" + id.String()
		files = append(files, map[string]any{"owner": "post", "role": "gallery", "asset": digest, "display_name": media.name})
	}
	blueprint["files"] = files
	return blueprint
}

func assertReportedDocumentReadBudget(t *testing.T, f *documentFixture, post, document uuid.UUID) {
	t.Helper()
	const query = `query($id:UUID!){node(id:$id){... on Post{content{... on DocumentContent{document{id}}}}}}`
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for i := range samples {
		start := time.Now()
		result := f.graphql(t, t.Context(), f.member, query, map[string]any{"id": post})
		elapsed := time.Since(start)
		var got struct {
			Data struct {
				Node struct {
					Content struct{ Document struct{ ID uuid.UUID } }
				}
			}
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &got))
		require.Empty(t, got.Errors, result.Body.String())
		require.Equal(t, document, got.Data.Node.Content.Document.ID)
		require.Positive(t, got.Extensions.SQLQueries)
		samples[i] = testkit.BudgetSample{SQLQueries: got.Extensions.SQLQueries, SQLControls: got.Extensions.SQLControls, Elapsed: elapsed}
	}
	t.Logf("response document read SQL %d plus %d controls", samples[0].SQLQueries, samples[0].SQLControls)
	testkit.AssertBudget(t, query, "reportable Office response read", samples)
}

func TestReportingOutageLeavesCoreServing(t *testing.T) {
	f, ctx := newReportingCore(t, t.Context())
	es := httptest.NewServer(http.NotFoundHandler())
	es.Close() // Elasticsearch is unreachable
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	require.NoError(t, serveWithOutbox(ctx, f.store, f.outbox(t, es.URL), f.broker, zap.NewNop(), func(serving context.Context) error {
		require.Eventually(t, func() bool { _, err := f.js.Consumer(ctx, natsadapter.StreamName, "reporting"); return err == nil }, 10*time.Second, 10*time.Millisecond)
		f.enqueue(t, ctx)
		require.Eventually(t, func() bool {
			var letters int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='outbox' AND action='dead_letter'
 AND payload->>'capability'='reporting'`).Scan(&letters))
			return letters == 1
		}, 20*time.Second, 20*time.Millisecond)
		require.NoError(t, serving.Err(), "core keeps serving while reporting dead-letters")
		return nil
	}))
}

func TestReportingPartialConfigurationRefusesStart(t *testing.T) {
	for key, value := range map[string]string{
		"DB_TRANSACTION_TIMEOUT": "30s", "IDENTITY_ENABLED": "true", "CAPABILITY_CONSUMER_BACKOFF": "1s,5s", "ENVIRONMENT": "test",
		"KRATOS_OIDC_ENABLED_PROVIDERS": "",
		"ENABLE_NON_INTERACTIVE_LOGIN":  "false", "SESSION_SIGNING_KEY": strings.Repeat("ab", 32), "PRE_AUTH_COOKIE_SIGNING_KEY": strings.Repeat("cd", 32),
		"OIDC_HTTP_TIMEOUT": "5s", "OIDC_SESSION_COOKIE_IDLE_TTL_S": "1209600", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S": "2592000",
		"TRUSTED_PROXY_CIDRS": "", "TRUSTED_PROXY_MAX_HOPS": "", "DATABASE_URL": "invalid database URL",
		"PUBLIC_CONFIG":     `{"links":[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"}]}`,
		"ELASTICSEARCH_URL": "https://es.example:9200", "ELASTICSEARCH_API_KEY": "", "ELASTIC_INDEX_ACTIVITY_NAME": "contribution-events-phoenix-test",
	} {
		t.Setenv(key, value)
	}
	_, err := config.LoadCore()
	require.ErrorContains(t, err, "ELASTICSEARCH_API_KEY", "a partial reporting configuration fails the start before any dependency is opened")
}
