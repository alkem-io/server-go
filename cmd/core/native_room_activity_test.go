package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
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
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type roomActivityCase struct {
	room, subject        uuid.UUID
	name, outbox, report string
}

func nativeActivityRooms(t *testing.T, f reportingCore) (uuid.UUID, uuid.UUID, []roomActivityCase) {
	t.Helper()
	ctx := t.Context()
	var root, space, callout, response uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity_ancestors($1) WHERE entity_type='space'`, f.office).Scan(&root))
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'closed')::authz_scalar
 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, root)
	require.NoError(t, err)
	cases := []roomActivityCase{
		{name: "discussion-comment", outbox: "activity.discussion.comment.v1", report: "CALLOUT_COMMENT_CREATED"},
		{name: "post-comment", outbox: "activity.post.comment.v1", report: "CALLOUT_POST_COMMENT_CREATED"},
		{name: "update-sent", outbox: "activity.update.sent.v1", report: "UPDATE_CREATED"},
	}
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: f.owner, Effective: f.owner}); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT create_space_graph($1,'room-activity-child','Room activity child',
 '{"parent_rights_policy":"inherit","visibility":"active","allow_callouts":true}',p_created_by=>$2)`, root, f.owner).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `WITH callout AS (INSERT INTO post(id,content_kind,response_kind)
 VALUES(create_entity_with_profile('post',$1,'callout','Callout',p_created_by=>$2),'text','text') RETURNING id),
 response AS (INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',id,NULL,'Response',p_created_by=>$2),'text' FROM callout RETURNING id)
 SELECT callout.id,response.id FROM callout CROSS JOIN response`, space, f.owner).Scan(&callout, &response); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar
 WHERE entity_id IN ($1,$2) AND fact_id='draft_filter'`, callout, response); err != nil {
			return err
		}
		for i, owner := range []uuid.UUID{callout, response, space} {
			roomKind := "comments"
			if owner == space {
				roomKind = "updates"
			}
			if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind) VALUES(create_entity_with_profile('room',$1,NULL,'Activity room',p_created_by=>$2),$3)
 RETURNING id`, owner, f.owner, roomKind).Scan(&cases[i].room); err != nil {
				return err
			}
			cases[i].subject = owner
		}
		cases[2].subject = cases[2].room
		return nil
	}))
	return root, space, cases
}

func TestMatrixRoomActivityThroughOutbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f, ctx := newReportingCore(t, ctx)
	root, scope, cases := nativeActivityRooms(t, f)
	forum := peekForumRoom(t, f.pool, f.owner)
	pool, trace := roomActivityTracePool(t, f.pool)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: f.external, RequesterID: f.owner, EffectiveID: f.owner, DeviceID: "ROOM-ACTIVITY"},
	})
	var peer uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'A','Peer','A Peer')->>'user_id')::uuid`,
		"room-peer-"+uuid.NewString()[:8], uuid.NewString()+"@test.invalid").Scan(&peer))
	conversations := app.ConversationService{Rooms: f.store}
	member := app.WithActor(ctx, app.ActorContext{Requester: f.owner, Effective: f.owner})
	direct, err := conversations.CreateConversation(member, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	group, err := conversations.CreateConversation(member, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	type document struct {
		Type string
		ID   uuid.UUID
	}
	reports := make(chan document, 10)
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report document
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reports <- report
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(es.Close)
	deliveryPool, deliveryTrace := roomActivityTracePool(t, f.pool)
	source := pgscope.New(deliveryPool)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	deliveryStore := postgres.NewStore(source, config.DefaultCorePolicy())
	deliveryStore.SetRegistry(registry)
	consumerFixture := f
	consumerFixture.store = deliveryStore
	outbox := consumerFixture.outbox(t, es.URL)
	outbox.poll = outboxPollInterval // the read counts below are those of the relay's production cadence
	for _, binding := range registry.Bindings {
		if binding.Handler == app.ActivityHandlerName {
			outbox.bindings = append(outbox.bindings, binding)
		}
	}
	outbox.handlers[app.ActivityHandlerName] = app.NewActivityConsumer(deliveryStore, f.core, zap.NewNop())
	require.NoError(t, serveWithOutbox(ctx, f.store, outbox, f.broker, zap.NewNop(), func(ctx context.Context) error {
		body := []byte(`{"msgtype":"m.text","body":"synthetic comment"}`)
		wantReports := make(map[string]uuid.UUID, len(cases))
		events := make(map[string]string, len(cases))
		for _, tc := range cases {
			wire := trace.send(t, stack, tc.room, tc.name, body)
			require.Equal(t, wire, stack.send(t, tc.room, tc.name, body, http.StatusOK))
			assertRoomActivityFact(t, f, tc, scope, root, wire)
			events[tc.name] = wire
			wantReports[tc.report] = tc.subject
		}
		events["forum"] = trace.send(t, stack, forum, "forum", body)
		trace.send(t, stack, direct, "direct", body)
		trace.send(t, stack, group, "group", body)
		require.EqualValues(t, 3, trace.plain.Load(), "forum, direct and group sends use the plain summary update")
		require.EqualValues(t, len(cases), trace.activity.Load(), "only the three content sends read the activity path")
		var count int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind LIKE 'activity.%'`).Scan(&count))
		require.Equal(t, len(cases), count, "replay and sends on the plain path add no activity")
		require.Eventually(t, func() bool {
			return f.pool.QueryRow(ctx, `SELECT count(*) FROM activity WHERE scope_id=$1`, scope).Scan(&count) == nil && count == len(cases)
		}, 5*time.Second, 20*time.Millisecond)
		for range cases {
			select {
			case report := <-reports:
				require.Equal(t, wantReports[report.Type], report.ID)
				delete(wantReports, report.Type)
			case <-ctx.Done():
				t.Fatal("reporting did not receive all three native sends")
			}
		}
		assertRoomDeliveryReads(t, ctx, f, deliveryTrace, len(cases))
		assertRoomActivityFeed(t, f, scope, forum, cases, stack, events, peer)
		return nil
	}))
}

func roomActivityTracePool(t *testing.T, pool *pgxpool.Pool) (*pgxpool.Pool, *roomSummaryTrace) {
	t.Helper()
	trace := &roomSummaryTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	return traced, trace
}

type roomSummaryTrace struct {
	plain, activity, queries, sends, attempts, sources, redaction, retention, projection atomic.Int32
}

func (trace *roomSummaryTrace) send(t *testing.T, stack matrixMediaStack, room uuid.UUID, name string, body []byte) string {
	t.Helper()
	queries, sends := trace.queries.Load(), trace.sends.Load()
	id := stack.send(t, room, name, body, http.StatusOK)
	t.Logf("%s sends=%d named=%d", name, trace.sends.Load()-sends, trace.queries.Load()-queries)
	return id
}

func assertRoomDeliveryReads(t *testing.T, ctx context.Context, f reportingCore, trace *roomSummaryTrace, activities int) {
	t.Helper()
	for _, name := range []string{"activity", "reporting"} {
		c, err := f.js.Consumer(ctx, natsadapter.StreamName, name)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			info, err := c.Info(ctx)
			return err == nil && info.NumAckPending == 0 && info.NumPending == 0
		}, 5*time.Second, 20*time.Millisecond)
	}
	t.Logf("delivery attempts=%d sources=%d redactions=%d retention=%d projection=%d",
		trace.attempts.Load(), trace.sources.Load(), trace.redaction.Load(), trace.retention.Load(), trace.projection.Load())
	require.Zero(t, trace.attempts.Load())
	require.Zero(t, trace.retention.Load())
	require.EqualValues(t, activities*2+3, trace.sources.Load(), "one retained read per delivery")
	require.EqualValues(t, activities, trace.projection.Load())
}

func (trace *roomSummaryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace.sends.Add(1)
	name := pgscope.StatementName(data.SQL)
	if name != "raw SQL" {
		trace.queries.Add(1)
	}
	switch name {
	case "RecordNativeMessageText":
		trace.plain.Add(1)
	case "RecordNativeMessageTextWithActivity":
		trace.activity.Add(1)
	case "CurrentOutboxAttempt":
		trace.attempts.Add(1)
	case "ActivitySource":
		trace.sources.Add(1)
	case "RedactActivityPayload":
		trace.redaction.Add(1)
	case "ActivityRetention":
		trace.retention.Add(1)
	case "MaterializeActivity":
		trace.projection.Add(1)
	}
	return ctx
}

func (*roomSummaryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func assertRoomActivityFact(t *testing.T, f reportingCore, tc roomActivityCase, scope, root uuid.UUID, wire string) {
	t.Helper()
	var subject, message, actualScope, actualRoot, actor uuid.UUID
	var occurred, origin time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (o.payload->>'subject_id')::uuid,m.id,(o.payload->>'scope_id')::uuid,
 (o.payload->>'root_space_id')::uuid,(o.payload#>>'{attribution,effective}')::uuid,
 (o.payload->>'occurred_at')::timestamptz,to_timestamp(m.origin_server_ts/1000.0)
 FROM outbox o JOIN message m ON m.id=(o.payload->>'message_id')::uuid AND m.scope_id=o.aggregate_id
 WHERE o.kind=$1 AND o.aggregate_id=$2`, tc.outbox, tc.room).Scan(&subject, &message, &actualScope, &actualRoot, &actor, &occurred, &origin))
	require.Equal(t, tc.subject, subject)
	require.Equal(t, matrixclient.Event(message), wire)
	require.Equal(t, scope, actualScope)
	require.Equal(t, root, actualRoot)
	require.Equal(t, f.owner, actor)
	require.True(t, origin.Equal(occurred))
	var spaceName string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(node->>'name','')
 FROM outbox o CROSS JOIN LATERAL jsonb_array_elements(o.payload#>'{reporting,chain}') node
 WHERE o.kind='chat.message.changed.v1' AND o.aggregate_id=$1 AND node->>'id'=$2::uuid::text`, tc.room, scope).Scan(&spaceName))
	require.Equal(t, "Room activity child", spaceName)
}

func assertRoomActivityFeed(t *testing.T, f reportingCore, scope, forum uuid.UUID, cases []roomActivityCase, stack matrixMediaStack, events map[string]string, peer uuid.UUID) {
	t.Helper()
	poolConfig := f.pool.Config()
	poolConfig.ConnConfig.Tracer = postgres.SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	services := &app.Services{
		ActivityRead:  &app.ActivityRead{Repo: store, Reader: &app.SubtreeService{Repository: store}},
		Notifications: &app.NotificationService{Repo: store.Notifications()},
	}
	graph := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	}), true, false)
	const query = `query($space:UUID!){
		spaceActivity(space:$space){edges{node{type messageText subject{id}}}}
		notifications{edges{node{type messageText}}}
	}`
	purposes := []string{"space_collaboration_callout_comment", "space_collaboration_callout_post_contribution_comment",
		"space_communication_updates", "platform_forum_discussion_comment"}
	inboxCases := append(slices.Clone(cases), roomActivityCase{room: forum, name: "forum"})
	for i, tc := range inboxCases {
		message, err := matrixclient.ParseEvent(events[tc.name])
		require.NoError(t, err)
		recipients, spaces := []uuid.UUID{f.owner, peer}, []uuid.UUID{scope}
		if tc.name == "forum" {
			recipients, spaces = []uuid.UUID{f.owner}, []uuid.UUID{}
		}
		_, err = f.pool.Exec(t.Context(), `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload)
		 SELECT uuidv7(),recipient,$2,t.id,jsonb_build_object('refs',jsonb_build_object('rooms',ARRAY[$3::uuid],'messages',ARRAY[$4::uuid],'spaces',$6::uuid[]))
		 FROM unnest($1::uuid[]) AS recipient CROSS JOIN attribute_type t
		 WHERE t.namespace='core' AND t.kind='notification' AND t.name=$5`, recipients, i+1, tc.room, message, purposes[i], spaces)
		require.NoError(t, err)
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]uuid.UUID{"space": scope}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.owner, Effective: f.owner})
	type card struct {
		Type        string
		MessageText *string
		Subject     struct{ ID uuid.UUID }
	}
	type connection struct{ Edges []struct{ Node card } }
	type feedResponse struct {
		Data       struct{ SpaceActivity, Notifications connection }
		Errors     []json.RawMessage
		Extensions struct{ SQLQueries, SQLControls int }
	}
	measure := func(ctx context.Context) (feedResponse, testkit.BudgetSample) {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		start := time.Now()
		graph.ServeHTTP(response, req)
		elapsed := time.Since(start)
		var got feedResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
		require.Empty(t, got.Errors, response.Body.String())
		require.Positive(t, got.Extensions.SQLQueries)
		return got, testkit.BudgetSample{SQLQueries: got.Extensions.SQLQueries, SQLControls: got.Extensions.SQLControls, Elapsed: elapsed}
	}
	got, first := measure(ctx)
	want := map[string]uuid.UUID{}
	for _, tc := range cases {
		want[tc.name] = tc.subject
	}
	for _, edge := range got.Data.SpaceActivity.Edges {
		require.Equal(t, want[edge.Node.Type], edge.Node.Subject.ID)
		require.Equal(t, new("synthetic comment"), edge.Node.MessageText)
		delete(want, edge.Node.Type)
	}
	require.Empty(t, want)
	require.Len(t, got.Data.Notifications.Edges, len(purposes))
	for _, edge := range got.Data.Notifications.Edges {
		require.Contains(t, purposes, edge.Node.Type)
		require.Equal(t, new("synthetic comment"), edge.Node.MessageText)
	}
	samples := make([]testkit.BudgetSample, 1, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	samples[0] = first
	for len(samples) < cap(samples) {
		_, sample := measure(ctx)
		samples = append(samples, sample)
	}
	t.Logf("spaceActivity and notifications SQL %d, controls %d", first.SQLQueries, first.SQLControls)
	testkit.AssertBudget(t, query, "Matrix comment and update activity feed", samples)
	peerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: peer, Effective: peer})
	denied, _ := measure(peerCtx)
	require.Empty(t, denied.Data.SpaceActivity.Edges)
	require.Empty(t, denied.Data.Notifications.Edges)

	corrected, original := "The full edited comment", "synthetic comment"
	for _, tc := range cases[:2] {
		edit := fmt.Appendf(nil, `{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":%q},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, corrected, events[tc.name])
		stack.send(t, tc.room, tc.name+"-edit", edit, http.StatusOK)
	}
	edited, _ := measure(ctx)
	require.Len(t, edited.Data.SpaceActivity.Edges, len(cases))
	require.Len(t, edited.Data.Notifications.Edges, len(inboxCases))
	uncorrected := map[string]*string{"update-sent": &original, "space_communication_updates": &original, "platform_forum_discussion_comment": &original}
	for _, edge := range slices.Concat(edited.Data.SpaceActivity.Edges, edited.Data.Notifications.Edges) {
		require.Equal(t, cmp.Or(uncorrected[edge.Node.Type], &corrected), edge.Node.MessageText)
	}
	for _, tc := range cases[:2] {
		stack.redact(t, tc.room, events[tc.name], tc.name+"-redact")
	}
	redacted, _ := measure(ctx)
	require.Len(t, redacted.Data.SpaceActivity.Edges, len(cases))
	require.Len(t, redacted.Data.Notifications.Edges, len(inboxCases))
	for _, edge := range slices.Concat(redacted.Data.SpaceActivity.Edges, redacted.Data.Notifications.Edges) {
		require.Equal(t, uncorrected[edge.Node.Type], edge.Node.MessageText)
	}
}
