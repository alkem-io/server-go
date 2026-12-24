package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const vcFixtureProviderKey = "synthetic-vc-provider-key"

func TestMatrixVCInvocationOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, subject := convOtherActor(t, pool, "vc-mention-sender", "VC mention sender")
	peer, _ := convOtherActor(t, pool, "vc-mention-peer", "VC mention peer")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "VC-INVOCATION"},
	})
	service, js := testVCInvocationWorkers(t, pool, stack.ids, runtimeStartupNATS(t))
	consumer, err := js.CreateOrUpdateConsumer(ctx, natsadapter.StreamName, jetstream.ConsumerConfig{
		FilterSubject: "alkemio.ai.invoke.generic.*", AckPolicy: jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)
	content := fmt.Appendf(nil, `{"msgtype":"m.text","body":"What is the plan?","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(vc))
	first := stack.send(t, room, "vc-mention", content, http.StatusOK)
	require.Equal(t, first, stack.send(t, room, "vc-mention", content, http.StatusOK))
	messageID, err := matrixclient.ParseEvent(first)
	require.NoError(t, err)
	command, err := consumer.Next(jetstream.FetchMaxWait(15 * time.Second))
	require.NoError(t, err)
	var envelope struct {
		Kind    string
		Payload app.VCInvocationRef
	}
	require.NoError(t, json.Unmarshal(command.Data(), &envelope))
	require.Equal(t, "ai.invoke.generic", envelope.Kind)
	require.Equal(t, app.VCInvocationRef{InvocationID: app.VCInvocationID(messageID, vc), MessageID: messageID}, envelope.Payload)
	require.NotEmpty(t, command.Headers().Get("Nats-Msg-Id"))
	require.NotContains(t, string(command.Data()), "What is the plan?")
	require.NotContains(t, string(command.Data()), vcFixtureProviderKey)

	input := testVCInvocationInput(t, service, envelope.Payload)
	require.Equal(t, "generic", input.Engine)
	require.Equal(t, user, input.UserID)
	require.Equal(t, "What is the plan?", input.Message)
	require.NotNil(t, input.External)
	require.Equal(t, vcFixtureProviderKey, input.External.APIKey)
	require.NoError(t, command.DoubleAck(ctx))
	result := app.VCCompletion{VCInvocationRef: envelope.Payload, Version: 1, Body: "Start with a plan.", ExternalRef: "engine-thread"}
	completion, err := json.Marshal(result)
	require.NoError(t, err)
	for range 2 {
		_, err = js.Publish(ctx, natsadapter.VCCompletionSubject, completion)
		require.NoError(t, err)
	}
	intake, err := js.Consumer(ctx, natsadapter.StreamName, "vc-engine-completion")
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		info, err := intake.Info(ctx)
		require.NoError(c, err)
		require.Equal(c, uint64(2), info.AckFloor.Consumer)
	}, 10*time.Second, 100*time.Millisecond)
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM ai_invocation WHERE id=$1`, result.InvocationID).Scan(&status))
	require.Equal(t, "done", status)
	testVCInvocationReply(t, pool, stack, room, vc, first, result.Body)
	var continuation string
	require.NoError(t, pool.QueryRow(ctx, `SELECT external_ref FROM room_agent WHERE room_id=$1`, room).Scan(&continuation))
	require.Equal(t, result.ExternalRef, continuation)
}

func TestVCReplyDropsResetBetweenAdmissionAndInsert(t *testing.T) {
	// Serial: sets the environment for the test.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, _ := convOtherActor(t, pool, "vc-reset-sender", "VC reset sender")
	vc := testVCInvocationPersona(t, pool, user)
	room := convRoom(t, pool, user, vc, true)
	_, err := pool.Exec(ctx, `UPDATE credential SET actor_type='virtual_contributor' WHERE resource_id=$1 AND actor_id=$2`, room, vc)
	require.NoError(t, err)
	var message uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
	 SELECT $1,1,id,$2,'{"body":"Question"}' FROM attribute_type WHERE namespace='native' AND name='text'
	 RETURNING id`, room, user).Scan(&message))
	invocation := app.VCInvocationID(message, vc)
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
	 SELECT $1,$2,$3,'query',$4,parent_id,'done' FROM entity WHERE id=$2`, invocation, vc, user, room)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO room_agent(room_id,agent_id) VALUES($1,$2)`, room, vc)
	require.NoError(t, err)
	resets := 0
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	tracer := vcResetOnInsert{QueryTracer: postgres.QueryTracer(false), reset: func() {
		require.NoError(t, store.ResetConversation(app.WithActor(ctx, app.ActorContext{Effective: user, Requester: user}), room))
		resets++
	}}
	service, _, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, tracer)
	payload, err := json.Marshal(app.VCCompletion{Version: 1, Body: "stale reply", ExternalRef: "stale thread",
		VCInvocationRef: app.VCInvocationRef{InvocationID: invocation, MessageID: message}})
	require.NoError(t, err)
	require.NoError(t, service.Handle(ctx, app.OutboxMessage{Kind: app.VCResultKind, Payload: payload}))
	require.Equal(t, 1, resets)
	// The VC's only message is the reset's notice: the reply admitted before the reset is dropped.
	var dropped bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT external_ref IS NULL AND (SELECT array_agg(payload->>'body') FROM message
	 WHERE scope_id=$1 AND sender_id=$2)=ARRAY[$3::text] FROM room_agent WHERE room_id=$1`, room, vc, app.ConversationResetNotice).Scan(&dropped))
	require.True(t, dropped)
}

type vcResetOnInsert struct {
	pgx.QueryTracer
	reset func()
}

func (t vcResetOnInsert) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: InsertNativeMessage ") {
		t.reset()
	}
	return t.QueryTracer.TraceQueryStart(ctx, conn, data)
}

func TestVCInvocationSQLSends(t *testing.T) {
	// Serial: sets the environment for the test.
	pool := testkit.RegistryDatabase(t)
	user, subject := convOtherActor(t, pool, "vc-budget-sender", "VC budget sender")
	peer, _ := convOtherActor(t, pool, "vc-budget-peer", "VC budget peer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "VC-BUDGET"},
	})
	service, store, _ := testVCInvocationService(t, pool, stack.ids, postgres.QueryTracer(false))
	_, err := service.Input(t.Context(), app.VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()})
	require.ErrorIs(t, err, domain.ErrNotFound) // Load connection codecs before counting request sends.
	for _, tc := range []struct{ candidates, sends int }{{0, 3}, {1, 6}, {3, 6}} {
		t.Run(strconv.Itoa(tc.candidates)+"_candidates", func(t *testing.T) {
			room := convRoom(t, pool, user, peer, false)
			agents := make([]uuid.UUID, tc.candidates)
			for i := range agents {
				agents[i] = testVCInvocationAgent(t, pool, user, room)
			}
			event := stack.send(t, room, "vc-budget", []byte(`{"msgtype":"m.text","body":"What is the plan?"}`), http.StatusOK)
			testVCFactSends(t, pool, store, service, room, "chat.message.changed.v1", tc.sends)
			var invocations, commands int
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT
			 (SELECT count(*) FROM ai_invocation WHERE target_id=$1),
			 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='ai.invoke.generic')`, room).Scan(&invocations, &commands))
			require.Equal(t, tc.candidates, invocations)
			require.Equal(t, tc.candidates, commands)
			if tc.candidates != 1 {
				return
			}
			message, err := matrixclient.ParseEvent(event)
			require.NoError(t, err)
			ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(message, agents[0]), MessageID: message}
			testVCCompletionSends(t, pool, store, service, room, ref)
		})
	}
}

func testVCCompletionSends(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, service app.VCInvocations, room uuid.UUID, ref app.VCInvocationRef) {
	t.Helper()
	ctx := t.Context()
	result := app.VCCompletion{VCInvocationRef: ref, Version: 1, Body: "Start with a plan.", ExternalRef: "engine-thread"}
	assertVCQuerySends(t, "engine input", 3, func(ctx context.Context) error { // the input, then its history
		_, err := service.Input(ctx, ref)
		return err
	})
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
	require.Equal(t, "running", status)
	assertVCQuerySends(t, "completion", 5, func(ctx context.Context) error { return service.Complete(ctx, result) })
	testVCFactSends(t, pool, store, service, room, app.VCResultKind, 12)
}

func testVCFactSends(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, service app.VCInvocations, room uuid.UUID, kind string, want int) {
	t.Helper()
	var event app.OutboxMessage
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT id,kind,aggregate_id,payload,created_at,redelivery
	 FROM outbox WHERE aggregate_id=$1 AND kind=$2`, room, kind).Scan(
		&event.ID, &event.Kind, &event.AggregateID, &event.Payload, &event.CreatedAt, &event.Redelivery))
	assertVCQuerySends(t, kind, want, func(ctx context.Context) error {
		attempts, err := store.CurrentOutboxAttempts(ctx, []int64{event.ID})
		require.NoError(t, err)
		require.Equal(t, map[int64]int16{event.ID: event.Redelivery}, attempts)
		return service.Handle(ctx, event)
	})
}

func assertVCQuerySends(t *testing.T, label string, want int, run func(context.Context) error) {
	t.Helper()
	stats := &app.SQLStats{}
	require.NoError(t, run(app.WithSQLStats(t.Context(), stats)))
	queries, _ := stats.Snapshot()
	t.Logf("%s: %d SQL sends, %d transaction controls", label, queries, stats.Controls())
	require.Equal(t, want, queries, label)
}

func testVCInvocationAgent(t *testing.T, pool *pgxpool.Pool, user, room uuid.UUID) uuid.UUID {
	t.Helper()
	agent := testVCInvocationPersona(t, pool, user)
	_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, agent, room)
	require.NoError(t, err)
	return agent
}

func testVCInvocationPersona(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) uuid.UUID {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	ctx := t.Context()
	var agent, persona uuid.UUID
	key := uuid.New()
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_agent_graph(
	 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Plan contributor',
	 'generic',jsonb_build_object('external',jsonb_build_object('secret_id',$2::uuid)),'none',p_created_by=>$1)->>'agent_id')::uuid`, user, key).Scan(&agent))
	require.NoError(t, pool.QueryRow(ctx, `SELECT ai_persona_id FROM agent WHERE id=$1`, agent).Scan(&persona))
	ciphertext, err := config.SealPersonaSecret(key, []byte(vcFixtureProviderKey))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO secret(id,owner_entity_id,kind,ciphertext) VALUES($1,$2,'api_key',$3)`, key, persona, ciphertext)
	require.NoError(t, err)
	return agent
}

func testVCInvocationWorkers(t *testing.T, pool *pgxpool.Pool, ids matrixclient.MatrixIDs, natsURL string) (app.VCInvocations, jetstream.JetStream) {
	t.Helper()
	service, store, registry := testVCInvocationService(t, pool, ids, postgres.QueryTracer(false))
	ctx := t.Context()
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Handler == app.VCInvocationHandler {
			bindings = append(bindings, binding)
		}
	}
	broker := testBroker(t, natsURL)
	engine, err := natsgo.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(engine.Close)
	js, err := jetstream.New(engine)
	require.NoError(t, err)
	workerCtx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveWithOutbox(workerCtx, store, coreOutbox{bindings: bindings, deadLetters: store, backoff: []time.Duration{time.Second},
			handlers: map[string]app.ConsumerHandler{app.VCInvocationHandler: service}, vcCompletion: service.Complete,
		}, broker, zap.NewNop(), func(ctx context.Context) error {
			close(ready)
			<-ctx.Done()
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("VC invocation workers did not stop")
		}
	})
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("VC invocation workers did not start")
	}
	return service, js
}

func testVCInvocationService(t *testing.T, pool *pgxpool.Pool, ids matrixclient.MatrixIDs, tracer pgx.QueryTracer) (app.VCInvocations, *postgres.Store, postgres.RegistryData) {
	t.Helper()
	ctx := t.Context()
	traced := pool.Config()
	traced.ConnConfig.Tracer = tracer
	requests, err := pgxpool.NewWithConfig(ctx, traced)
	require.NoError(t, err)
	t.Cleanup(requests.Close)
	source := pgscope.New(requests)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	system, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	return app.VCInvocations{Actor: system, Repository: postgres.VCInvocationStore{
		Store: store, Renderer: matrixclient.Envelopes{IDs: ids}, OpenSecret: config.OpenPersonaSecret,
	}}, store, registry
}

func testVCInvocationInput(t *testing.T, service app.VCInvocations, ref app.VCInvocationRef) app.VCInvocationInput {
	t.Helper()
	server := testVCInvocationListener(t, service)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: time.Second}
	endpoint := server.URL + "/internal/ai/invocations/" + ref.InvocationID.String()
	foreign, err := client.Get(endpoint + "?message_id=" + uuid.NewString())
	require.NoError(t, err)
	require.NoError(t, foreign.Body.Close())
	require.Equal(t, http.StatusNotFound, foreign.StatusCode)
	response, err := client.Get(endpoint + "?message_id=" + ref.MessageID.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, 2, response.ProtoMajor)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	var input app.VCInvocationInput
	require.NoError(t, json.NewDecoder(response.Body).Decode(&input))
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.Equal(t, "3", response.Trailer.Get("Test-SQL-Queries")) // the input, then its history
	return input
}

func testVCInvocationListener(t *testing.T, service app.VCInvocations) *httptest.Server {
	t.Helper()
	router := chi.NewRouter()
	handler := httpadapter.VCInvocationInput(service)
	router.Get("/internal/ai/invocations/{invocation}", func(w http.ResponseWriter, r *http.Request) {
		stats := &app.SQLStats{}
		w.Header().Add("Trailer", "Test-SQL-Queries")
		handler(w, r.WithContext(app.WithSQLStats(r.Context(), stats)))
		queries, _ := stats.Snapshot()
		w.Header().Set("Test-SQL-Queries", strconv.Itoa(queries))
	})
	server := httptest.NewUnstartedServer(router)
	server.Config = buildInternalServer(server.Listener.Addr().String(), router)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func testVCInvocationReply(t *testing.T, pool *pgxpool.Pool, stack matrixMediaStack, room, agent uuid.UUID, first, answer string) {
	t.Helper()
	ctx := t.Context()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var count int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND sender_id=$2`, room, agent).Scan(&count)
		require.NoError(c, err)
		require.Equal(c, 1, count)
	}, 15*time.Second, 100*time.Millisecond)
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/messages?dir=b&limit=5"
	page := stack.call(t, stack.core, http.MethodGet, path, "uploader", "", nil, http.StatusOK)
	var timeline struct {
		Chunk []struct {
			Sender  string
			Content struct {
				Body      string
				RelatesTo struct {
					Reply struct {
						EventID string `json:"event_id"`
					} `json:"m.in_reply_to"`
				} `json:"m.relates_to"`
			}
		}
	}
	require.NoError(t, json.Unmarshal(page, &timeline))
	require.Len(t, timeline.Chunk, 2)
	require.Equal(t, stack.ids.User(agent), timeline.Chunk[0].Sender)
	require.Equal(t, answer, timeline.Chunk[0].Content.Body)
	require.Equal(t, first, timeline.Chunk[0].Content.RelatesTo.Reply.EventID)
	var facts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='ai.result.v1' AND aggregate_id=$1`, room).Scan(&facts))
	require.Equal(t, 1, facts)
}
