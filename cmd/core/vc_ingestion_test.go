package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func ingestionRefresh(t *testing.T, f *documentFixture, agent uuid.UUID) []app.VCIngestionRef {
	t.Helper()
	var result any
	require.Empty(t, f.call(t, f.admin, refreshKnowledgeMutation, map[string]any{"id": agent}, &result))
	rows, err := f.pool.Query(t.Context(), `SELECT id,agent_id FROM ai_invocation WHERE agent_id=$1 AND operation='ingest' AND status='pending' ORDER BY id`, agent)
	require.NoError(t, err)
	defer rows.Close()
	refs := make([]app.VCIngestionRef, 0)
	for rows.Next() {
		var ref app.VCIngestionRef
		require.NoError(t, rows.Scan(&ref.InvocationID, &ref.AgentID))
		refs = append(refs, ref)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, refs)
	return refs
}

func ingestionStamp(t *testing.T, f *documentFixture, agent uuid.UUID) *time.Time {
	t.Helper()
	var stamp *time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.knowledge_ingested_at FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, agent).Scan(&stamp))
	return stamp
}

func ingestionPost(t *testing.T, f *documentFixture, parent uuid.UUID, title, body, status string) uuid.UUID {
	t.Helper()
	var post uuid.UUID
	if status == "published" {
		post = countPost(t, f, parent, f.admin, "text", nil)
		_, err := f.pool.Exec(t.Context(), `UPDATE profile SET display_name=$2,description=$3,updated_at=now() WHERE entity_id=$1`, post, title, body)
		require.NoError(t, err)
	} else {
		require.Equal(t, "draft", status)
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind)
      SELECT create_entity_with_profile('post',$1,NULL,$2,NULL,$3,$4),'text' RETURNING id`, parent, title, body, f.admin).Scan(&post))
		_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
      VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
      ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
		require.NoError(t, err)
	}
	return post
}

func TestVCKnowledgeRefreshOwnedSnapshot(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	published := ingestionPost(t, f, source, "Approved answer", "The answer is forty two.", "published")
	ingestionPost(t, f, source, "Unpublished answer", "Must not index this draft.", "draft")
	other := ingestionAgent(t, f, "expert", "owned", nil)
	var otherSource uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, other).Scan(&otherSource))
	ingestionPost(t, f, otherSource, "Unrelated knowledge", "Never index another owned base.", "published")
	var output any
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, refreshKnowledgeMutation, map[string]any{"id": agent}, &output))
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM ai_invocation WHERE agent_id=$1`, agent).Scan(&count))
	require.Zero(t, count)
	refs := ingestionRefresh(t, f, agent)
	require.Len(t, refs, 1)
	service := f.services.vcIngestions
	completion := app.VCIngestionCompletion{VCIngestionRef: refs[0], Version: 1}
	require.NoError(t, service.Complete(t.Context(), completion))
	require.Nil(t, ingestionStamp(t, f, agent), "queue admission is not success")
	input := ingestionHTTPInput(t, service, refs[0])
	require.Equal(t, "knowledge", input.Purpose)
	require.Equal(t, "knowledge_base", input.Type)
	require.Equal(t, &source, input.KnowledgeID)
	require.Equal(t, []app.VCIngestionDocument{{ID: published, Title: "Approved answer", Content: "The answer is forty two.", Source: "alkemio://post/" + published.String(), Type: "post"}}, input.Documents)
	again := ingestionHTTPInput(t, service, refs[0])
	require.Equal(t, input, again)
	for _, stale := range []app.VCIngestionRef{
		{InvocationID: refs[0].InvocationID, AgentID: other},
		{InvocationID: uuid.New(), AgentID: agent},
	} {
		_, err := service.Input(t.Context(), stale)
		require.ErrorIs(t, err, domain.ErrNotFound)
	}
	var currentStatus string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, refs[0].InvocationID).Scan(&currentStatus))
	require.Equal(t, "running", currentStatus)
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: app.VCIngestionRef{InvocationID: refs[0].InvocationID, AgentID: other}, Version: 1}))
	require.Nil(t, ingestionStamp(t, f, agent))
	require.NoError(t, service.Complete(t.Context(), completion))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)
	require.NoError(t, service.Complete(t.Context(), completion))
	require.Equal(t, stamp, ingestionStamp(t, f, agent))
	_, err := service.Input(t.Context(), refs[0])
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, refs[0].InvocationID).Scan(&currentStatus))
	require.Equal(t, "done", currentStatus)
	require.Equal(t, stamp, ingestionStamp(t, f, agent))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='ai.result.v1'`).Scan(&count))
	require.Zero(t, count, "ingestion never queues a chat reply")

	// A later refresh must replace changed content and explicitly deliver an empty snapshot after removal.
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description='The updated answer is seven.',updated_at=now() WHERE entity_id=$1`, published)
	require.NoError(t, err)
	updated := ingestionRefresh(t, f, agent)[0]
	input = ingestionHTTPInput(t, service, updated)
	require.Equal(t, "The updated answer is seven.", input.Documents[0].Content)
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: updated, Version: 1, Failed: true}))
	require.Equal(t, stamp, ingestionStamp(t, f, agent))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){deletePost(id:$id){deletedId}}`, map[string]any{"id": published}, &output))
	removed := ingestionRefresh(t, f, agent)[0]
	input = ingestionHTTPInput(t, service, removed)
	require.NotNil(t, input.Documents)
	require.Empty(t, input.Documents)
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"documents":[]`)
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: removed, Version: 1}))
	require.True(t, ingestionStamp(t, f, agent).After(*stamp))
}

func TestVCKnowledgeRefreshGuidanceSnapshot(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	service := f.services.vcIngestions
	for _, failed := range []bool{true, false} {
		refs := ingestionRefresh(t, f, agent)
		require.Len(t, refs, 1)
		ref := refs[0]
		require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
		require.Nil(t, ingestionStamp(t, f, agent), "pending success cannot publish a snapshot")
		input := ingestionHTTPInput(t, service, ref)
		require.Equal(t, "website", input.Type)
		require.Nil(t, input.KnowledgeID)
		require.Nil(t, input.Documents)
		require.Equal(t, []string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}, input.BaseURLs)
		require.Equal(t, input, ingestionHTTPInput(t, service, ref))
		completion := app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1, Failed: failed}
		require.NoError(t, service.Complete(t.Context(), completion))
		stamp := ingestionStamp(t, f, agent)
		if failed {
			require.Nil(t, stamp)
		} else {
			require.NotNil(t, stamp)
		}
		require.NoError(t, service.Complete(t.Context(), completion))
		require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
		require.Equal(t, stamp, ingestionStamp(t, f, agent))
		_, err := service.Input(t.Context(), ref)
		require.ErrorIs(t, err, domain.ErrNotFound)
		var status string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
		if failed {
			require.Equal(t, "failed", status)
		} else {
			require.Equal(t, "done", status)
		}
	}
}

func ingestionHTTPInput(t *testing.T, service app.VCIngestions, ref app.VCIngestionRef) app.VCIngestionInput {
	t.Helper()
	router := chi.NewRouter()
	router.Get("/internal/ai/ingestions/{invocation}", httpadapter.VCIngestionInput(service))
	server := httptest.NewUnstartedServer(router)
	server.Config = buildInternalServer(server.Listener.Addr().String(), router)
	server.Start()
	t.Cleanup(server.Close)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	endpoint := server.URL + "/internal/ai/ingestions/" + ref.InvocationID.String()
	wrong, err := client.Get(endpoint + "?agent_id=" + uuid.NewString())
	require.NoError(t, err)
	require.NoError(t, wrong.Body.Close())
	require.Equal(t, http.StatusNotFound, wrong.StatusCode)
	response, err := client.Get(endpoint + "?agent_id=" + ref.AgentID.String() + "&baseUrl=https://unapproved.invalid&baseUrls=https://unapproved.invalid")
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, 2, response.ProtoMajor)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	var wire map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(response.Body).Decode(&wire))
	raw, err := json.Marshal(wire)
	require.NoError(t, err)
	var input app.VCIngestionInput
	require.NoError(t, json.Unmarshal(raw, &input))
	if input.Type == "website" {
		require.JSONEq(t, `{"personaId":"`+input.PersonaID.String()+`","purpose":"knowledge","type":"website","baseUrls":["https://alkem.io","https://welcome.alkem.io","https://www.alkemio.org"]}`, string(raw))
	}
	if input.Type == "space" {
		require.Regexp(t, "^[0-9a-f]{64}$", input.KnowledgeRevision)
	} else {
		require.NotContains(t, string(raw), "knowledgeRevision")
	}
	return input
}

func TestVCKnowledgeRefreshSourceEligibility(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	service := f.services.vcIngestions
	var output any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
	_, err := f.pool.Exec(t.Context(), `UPDATE profile SET description='Space overview.', updated_at=now() WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	publicPost := ingestionPost(t, f, f.space, "Public information", "Approved public source.", "published")
	ingestionPost(t, f, f.space, "Private draft", "Not public yet.", "draft")
	ref := ingestionRefresh(t, f, agent)[0]
	input := ingestionHTTPInput(t, service, ref)
	require.Equal(t, "space", input.Type)
	require.Contains(t, input.Documents, app.VCIngestionDocument{ID: publicPost, Title: "Public information", Content: "Approved public source.", Source: "alkemio://post/" + publicPost.String(), Type: "post"})
	require.NotEmpty(t, input.Documents)
	require.Equal(t, f.space, input.Documents[0].ID)
	require.Equal(t, "Space overview.", input.Documents[0].Content)
	for _, doc := range input.Documents {
		require.NotEqual(t, "Private draft", doc.Title)
	}
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
	_, err = service.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrForbidden, "a manager's private access cannot become worker access")
	router := chi.NewRouter()
	router.Get("/internal/ai/ingestions/{invocation}", httpadapter.VCIngestionInput(service))
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, httptest.NewRequest(http.MethodGet, "/internal/ai/ingestions/"+ref.InvocationID.String()+"?agent_id="+agent.String(), nil))
	require.Equal(t, http.StatusNotFound, denied.Code)
	require.NotContains(t, denied.Body.String(), "Approved public source.")
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	var restrictedStatus string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&restrictedStatus))
	require.Equal(t, "failed", restrictedStatus)
	require.Nil(t, ingestionStamp(t, f, agent))

	// Changing the selected source invalidates an already admitted command.
	owned := ingestionAgent(t, f, "expert", "owned", nil)
	old := ingestionRefresh(t, f, owned)[0]
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": owned, "source": f.space}, &output))
	_, err = service.Input(t.Context(), old)
	require.ErrorIs(t, err, domain.ErrNotFound)
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, old.InvocationID).Scan(&status))
	require.Equal(t, "failed", status)
	require.Nil(t, ingestionStamp(t, f, owned))
	for _, tc := range []struct{ engine, message, code string }{
		{"generic", "Select a space or owned knowledge source before refreshing knowledge.", "KNOWLEDGE_REFRESH_SOURCE_REQUIRED"},
		{"openai-assistant", "This contributor engine does not support knowledge refresh.", "KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE"},
	} {
		unsupported := ingestionAgent(t, f, tc.engine, "none", nil)
		response := f.graphql(t, t.Context(), f.admin, refreshKnowledgeMutation, map[string]any{"id": unsupported})
		var answer fileAnswer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Equal(t, []string{tc.code}, answer.codes())
		require.Equal(t, tc.message, answer.Errors[0].Message)
	}
}

func TestVCKnowledgeRefreshMixedVisibilityDescendants(t *testing.T) {
	f := newDocumentFixture(t)
	var output any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Restricted child',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
		f.space, "child-"+uuid.NewString(), f.admin).Scan(&child))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": child}, &output))
	rootPost := ingestionPost(t, f, f.space, "Public root", "Eligible root content.", "published")
	childPost := ingestionPost(t, f, child, "Restricted content", "Must not index.", "published")
	public := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	page, err := f.services.Subtree.Page(public, app.SubtreeQuery{Root: f.space, IncludeRoot: true, RequireRoot: true, MaxDepth: 1,
		Types: []string{"space"}, Selection: app.SpaceSelection{Fields: []string{"about", "description"}}}, 100, nil)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.NotNil(t, page.Headers[child])
	require.True(t, page.Headers[child].CanReadField("description"))
	require.False(t, page.Headers[child].Has("READ"))
	agent := ingestionAgent(t, f, "expert", "space", &f.space)
	input := ingestionHTTPInput(t, f.services.vcIngestions, ingestionRefresh(t, f, agent)[0])
	ids := make([]uuid.UUID, len(input.Documents))
	for i, doc := range input.Documents {
		ids[i] = doc.ID
	}
	require.Contains(t, ids, f.space)
	require.Contains(t, ids, rootPost)
	require.NotContains(t, ids, child)
	require.NotContains(t, ids, childPost)
	// The same descendant becomes eligible when PostgreSQL grants public content access.
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": child}, &output))
	input = ingestionHTTPInput(t, f.services.vcIngestions, ingestionRefresh(t, f, agent)[0])
	ids = ids[:0]
	for _, doc := range input.Documents {
		ids = append(ids, doc.ID)
	}
	require.Contains(t, ids, child)
	require.Contains(t, ids, childPost)
}

func TestVCKnowledgeRefreshRefusesIncompleteSnapshot(t *testing.T) {
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&source))
	ingestionPost(t, f, source, "One answer", "Read must complete.", "published")
	ref := ingestionRefresh(t, f, agent)[0]
	for _, query := range []string{"ReadManualPostFeed", "ReadPostCaptureKeys", "ReadPosts"} {
		faults.fail.Store(new(query))
		_, err := f.services.vcIngestions.Input(t.Context(), ref)
		faults.fail.Store(nil)
		require.Error(t, err, query)
	}
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "pending", status)
	require.Nil(t, ingestionStamp(t, f, agent))
	// Returning 100 of 101 readable posts cannot prune the rest of the index.
	for i := 0; i < 100; i++ {
		ingestionPost(t, f, source, "Another answer", "Bounded source.", "published")
	}
	_, err := f.services.vcIngestions.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeRefreshJetStream(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	natsURL := runtimeStartupNATS(t)
	broker := testBroker(t, natsURL)
	engine, err := natsgo.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(engine.Close)
	js, err := jetstream.New(engine)
	require.NoError(t, err)
	commands, err := js.CreateOrUpdateConsumer(t.Context(), natsadapter.StreamName, jetstream.ConsumerConfig{
		Durable: "ingestion-test-" + uuid.NewString(), FilterSubject: "alkemio.ai.ingest.website." + agent.String(), AckPolicy: jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveWithOutbox(ctx, f.store, coreOutbox{vcIngestCompletion: f.services.vcIngestions.Complete}, broker, zap.NewNop(), func(ctx context.Context) error {
			close(ready)
			<-ctx.Done()
			return nil
		})
	}()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("ingestion workers did not stop")
		}
	})
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("ingestion workers did not start")
	}
	refs := ingestionRefresh(t, f, agent)
	batch, err := commands.Fetch(1, jetstream.FetchMaxWait(10*time.Second))
	require.NoError(t, err)
	received := make([]app.VCIngestionRef, 0, 1)
	for msg := range batch.Messages() {
		var envelope struct {
			Version     int       `json:"v"`
			Kind        string    `json:"kind"`
			AggregateID uuid.UUID `json:"aggregate_id"`
			Payload     struct {
				app.VCIngestionRef
				Authoring bool `json:"authoring"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(msg.Data(), &envelope))
		require.Equal(t, 1, envelope.Version)
		require.Equal(t, app.VCIngestWebsiteKind, envelope.Kind)
		require.Equal(t, agent, envelope.AggregateID)
		require.False(t, envelope.Payload.Authoring)
		require.Contains(t, refs, envelope.Payload.VCIngestionRef)
		input := ingestionHTTPInput(t, f.services.vcIngestions, envelope.Payload.VCIngestionRef)
		require.Equal(t, []string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}, input.BaseURLs)
		raw, err := json.Marshal(app.VCIngestionCompletion{VCIngestionRef: envelope.Payload.VCIngestionRef, Version: 1})
		require.NoError(t, err)
		for delivery := 0; delivery < 2; delivery++ {
			_, err = js.Publish(t.Context(), natsadapter.VCIngestionCompletionSubject, raw)
			require.NoError(t, err)
		}
		require.NoError(t, msg.DoubleAck(t.Context()))
		received = append(received, envelope.Payload.VCIngestionRef)
	}
	require.NoError(t, batch.Error())
	require.ElementsMatch(t, refs, received)
	require.Eventually(t, func() bool {
		var succeeded bool
		err := f.pool.QueryRow(t.Context(), `SELECT knowledge_ingested_at IS NOT NULL FROM ai_persona WHERE id=(SELECT ai_persona_id FROM agent WHERE id=$1)`, agent).Scan(&succeeded)
		return err == nil && succeeded
	}, 10*time.Second, 20*time.Millisecond)
	consumer, err := broker.VCIngestionCompletionConsumer(t.Context())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := consumer.Info(t.Context())
		return err == nil && info.NumAckPending == 0 && info.NumPending == 0
	}, 10*time.Second, 20*time.Millisecond)
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='ai.result.v1'`).Scan(&count))
	require.Zero(t, count)
	require.ErrorIs(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{Version: 2, VCIngestionRef: refs[0]}), app.ErrInvalidVCCompletion)
	// A query completion cannot be used to finish an ingestion operation.
	for _, ref := range refs {
		require.NoError(t, f.services.vcInvocations.Complete(t.Context(), app.VCCompletion{Version: 1, VCInvocationRef: app.VCInvocationRef{InvocationID: ref.InvocationID, MessageID: uuid.New()}, Body: "Not a chat result"}))
	}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='ai.result.v1'`).Scan(&count))
	require.Zero(t, count)
}

func TestVCKnowledgeRefreshOwnedReadDenial(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	foreign := ingestionAgent(t, f, "expert", "owned", nil)
	var foreignBase uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT knowledge_entity_id FROM agent WHERE id=$1`, foreign).Scan(&foreignBase))
	var output any
	require.Contains(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": foreignBase}, &output), "VALIDATION")
	ref := ingestionRefresh(t, f, agent)[0]
	ingestionHTTPInput(t, f.services.vcIngestions, ref)
	_, err := f.pool.Exec(t.Context(), `DELETE FROM credential WHERE actor_id=$1 AND resource_id=(SELECT parent_id FROM entity WHERE id=$2)`, f.admin, agent)
	require.NoError(t, err)
	_, err = f.services.vcIngestions.Input(t.Context(), ref)
	require.Error(t, err, "losing the actual caller's read access cannot be replaced with Core's service identity")
	require.Nil(t, ingestionStamp(t, f, agent))
}

func TestVCKnowledgeRefreshSupersedesWebsiteSnapshot(t *testing.T) {
	for _, status := range []string{"pending", "running"} {
		t.Run(status, func(t *testing.T) {
			f := newDocumentFixture(t)
			agent := ingestionAgent(t, f, "guidance", "none", nil)
			service := f.services.vcIngestions
			old := ingestionRefresh(t, f, agent)[0]
			if status == "running" {
				ingestionHTTPInput(t, service, old)
			}
			current := ingestionRefresh(t, f, agent)[0]
			_, err := service.Input(t.Context(), old)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: old, Version: 1}))
			var actual string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, old.InvocationID).Scan(&actual))
			require.Equal(t, "failed", actual)
			require.Nil(t, ingestionStamp(t, f, agent), "late completions from a superseded refresh cannot count toward success")
			ingestionHTTPInput(t, service, current)
			require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: current, Version: 1}))
			require.NotNil(t, ingestionStamp(t, f, agent))
		})
	}
}

func TestVCKnowledgeRefreshRejectsSuccessForChangedSource(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "expert", "owned", nil)
	service := f.services.vcIngestions
	previous := ingestionRefresh(t, f, agent)[0]
	ingestionHTTPInput(t, service, previous)
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: previous, Version: 1}))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)
	ref := ingestionRefresh(t, f, agent)[0]
	ingestionHTTPInput(t, service, ref)
	var output any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": f.space}, &output))
	require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "failed", status)
	require.Equal(t, stamp, ingestionStamp(t, f, agent), "success for the previous source cannot mark the selected source as ingested")
}

func TestVCLinkedSpaceAdmissionReadsOnlyParent(t *testing.T) {
	f := newDocumentFixture(t)
	var output any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, &output))
	for range 3 {
		ingestionPost(t, f, f.space, "Public answer", "Published content.", "published")
	}
	ctx := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	filter := app.PostFilter{Parent: &f.space, Order: "MANUAL"}
	fields := app.PostReadFields{ParentOnly: true, Selected: []string{}}
	result, err := f.services.Post.Read(ctx, filter, 1, nil, nil, fields)
	require.NoError(t, err)
	require.True(t, result.Page.Readable)
	require.Empty(t, result.Page.Rows)
	require.Zero(t, result.Page.Total)
	// The normal feed still enumerates the same published posts.
	result, err = f.services.Post.Read(ctx, filter, 1, nil, nil, app.PostReadFields{OrderOnly: true, Selected: []string{}})
	require.NoError(t, err)
	require.Len(t, result.Page.Rows, 1)
	require.GreaterOrEqual(t, result.Page.Total, 3)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, &output))
	_, err = f.services.Post.Read(ctx, filter, 1, nil, nil, fields)
	require.ErrorIs(t, err, domain.ErrForbidden)
}

func TestVCKnowledgeRefreshGuidanceIgnoresSelectedKnowledge(t *testing.T) {
	f := newDocumentFixture(t)
	for _, source := range []string{"owned", "space"} {
		t.Run(source, func(t *testing.T) {
			var selected *uuid.UUID
			if source == "space" {
				selected = &f.space
			}
			agent := ingestionAgent(t, f, "guidance", source, selected)
			var persona uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT ai_persona_id FROM agent WHERE id=$1`, agent).Scan(&persona))
			require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, refreshKnowledgeMutation, map[string]any{"id": agent}, new(any)))
			refs := ingestionRefresh(t, f, agent)
			require.Len(t, refs, 1)
			sites := make([]string, 0, 3)
			for _, ref := range refs {
				input := ingestionHTTPInput(t, f.services.vcIngestions, ref)
				require.Equal(t, persona, input.PersonaID)
				require.Equal(t, "website", input.Type)
				require.Nil(t, input.KnowledgeID)
				require.Nil(t, input.Documents)
				sites = append(sites, input.BaseURLs...)
			}
			require.Equal(t, []string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}, sites)
			if source == "owned" {
				require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": f.space}, new(any)))
				// An in-flight website job stays bound to its persona and approved roots after a knowledge change.
				input := ingestionHTTPInput(t, f.services.vcIngestions, refs[0])
				require.Equal(t, persona, input.PersonaID)
				require.Nil(t, input.KnowledgeID)
			}
			for _, ref := range refs {
				require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
			}
			require.NotNil(t, ingestionStamp(t, f, agent))
		})
	}
}

// A queued refresh of a linked space reads the space as the public does when the worker fetches it, not when it
// was admitted. If the space stopped being public in between, the read is refused, the refresh is closed as
// failed and nothing is recorded as refreshed.
func TestVCKnowledgeRefreshCaptureRechecksPublicAccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lose makes the source stop being public and returns the source the contributor is linked to.
		prepare func(t *testing.T, f *documentFixture) (source uuid.UUID, lose func())
	}{
		{name: "the space's own visibility", prepare: func(t *testing.T, f *documentFixture) (uuid.UUID, func()) {
			return f.space, func() {
				tag, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar
 WHERE entity_id=$1 AND fact_id='visibility'`, f.space)
				require.NoError(t, err)
				require.EqualValues(t, 1, tag.RowsAffected())
			}
		}},
		{name: "an ancestor's audience", prepare: func(t *testing.T, f *documentFixture) (uuid.UUID, func()) {
			var child uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Inheriting child',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
				f.space, "child-"+uuid.NewString(), f.admin).Scan(&child))
			return child, func() {
				require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:RESTRICTED){id}}`, map[string]any{"id": f.space}, new(any)))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDocumentFixture(t)
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setSpaceAudience(id:$id,audience:PUBLIC){id}}`, map[string]any{"id": f.space}, new(any)))
			source, lose := tc.prepare(t, f)
			ingestionPost(t, f, source, "Public information", "Captured only while public.", "published")
			agent := ingestionAgent(t, f, "expert", "space", &source)
			service := f.services.vcIngestions

			// While the space is public the same kind of refresh is captured.
			first := ingestionRefresh(t, f, agent)[0]
			input := ingestionHTTPInput(t, service, first)
			require.NotEmpty(t, input.Documents)

			admitted := ingestionRefresh(t, f, agent)[0]
			lose()
			router := chi.NewRouter()
			router.Get("/internal/ai/ingestions/{invocation}", httpadapter.VCIngestionInput(service))
			refused := httptest.NewRecorder()
			router.ServeHTTP(refused, httptest.NewRequest(http.MethodGet, "/internal/ai/ingestions/"+admitted.InvocationID.String()+"?agent_id="+agent.String(), nil))
			require.Equal(t, http.StatusNotFound, refused.Code)
			require.NotContains(t, refused.Body.String(), "Captured only while public.")
			var status string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, admitted.InvocationID).Scan(&status))
			require.Equal(t, "failed", status)
			// A worker that answers for either refresh afterwards records nothing.
			for _, ref := range []app.VCIngestionRef{first, admitted} {
				require.NoError(t, service.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
			}
			require.Nil(t, ingestionStamp(t, f, agent))
		})
	}
}
