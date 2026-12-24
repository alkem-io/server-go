package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestResetGuidanceConversationInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	user, account := resetConversationUser(t, pool)
	other, _ := resetConversationUser(t, pool)
	var agent, room, ordinary, message, original uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH a AS (
	 SELECT create_entity_with_profile('virtual_contributor',$1,$2,'Guidance',p_created_by=>$3) AS id
	) INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc','ready','virtual_contributor' FROM a RETURNING id`,
		account, "reset-vc-"+uuid.NewString()[:8], user).Scan(&agent))
	room = resetConversationRoom(t, pool, user, agent)
	ordinary = resetConversationRoom(t, pool, user, other)
	_, err := pool.Exec(ctx, `INSERT INTO room_agent(room_id,agent_id,external_ref) VALUES($1,$2,'previous-context')`, room, agent)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
	VALUES(uuidv7(),$1,$2,'query',$3,$4,'running') RETURNING id`, agent, user, room, account).Scan(&original))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
	SELECT $1,id,$2,1000,'{"body":"old history"}' FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id`, room, user).Scan(&message))
	_, err = pool.Exec(ctx, `INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id) VALUES($1,$2,$3)`, room, message, agent)
	require.NoError(t, err)
	// The user's read receipt on the history: a reset keeps it, with the messages it points into.
	_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
	 VALUES($1,$2,'receipt','unthreaded',$3,1000)`, room, user, message)
	require.NoError(t, err)
	file, locator := addResetConversationMedia(t, pool, room, user, 2000)
	_, err = pool.Exec(ctx, `UPDATE room SET message_count=2,last_message_at=to_timestamp(2) WHERE id=$1`, room)
	require.NoError(t, err)

	store := postgres.NewStore(pgscope.New(pool), config.CorePolicy{})
	handler := resetConversationHandler(store, &app.ConversationResetService{Repository: store})
	reset := func(requestCtx context.Context, handler http.Handler, actor, target uuid.UUID) string {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"query":     `mutation Reset($id: UUID!) { resetConversation(id: $id) { id messageCount lastMessageAt } }`,
			"variables": map[string]uuid.UUID{"id": target},
		})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(requestCtx, app.ActorContext{Effective: actor, Requester: actor}), http.MethodPost, "/graphql", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		return response.Body.String()
	}
	require.Contains(t, reset(ctx, handler, uuid.Nil, room), `"code":"FORBIDDEN"`)
	require.Contains(t, reset(ctx, handler, user, uuid.Nil), `"code":"VALIDATION"`)
	require.Contains(t, reset(ctx, handler, other, room), `"code":"FORBIDDEN"`)
	require.Contains(t, reset(ctx, handler, user, ordinary), `"code":"FORBIDDEN"`)
	require.Contains(t, reset(ctx, resetConversationHandler(store, nil), user, room), `"code":"UNAVAILABLE"`)
	for _, stage := range []string{
		"ResetConversationContext", "CancelConversationInvocations", "DeleteConversationReplyContexts",
		"InsertNativeMessage", "RecordNativeMessageText",
	} {
		t.Run("cancel "+stage, func(t *testing.T) {
			traced, requestCtx, trace := resetInterruptedAt(t, pool, stage)
			handler := resetConversationHandler(traced, &app.ConversationResetService{Repository: traced})
			reply := reset(requestCtx, handler, user, room)
			require.True(t, trace.fired)
			require.Contains(t, reply, `"errors"`)
			var rolledBack bool
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT b.external_ref='previous-context' AND b.reset_at IS NULL
			 AND i.status='running' AND r.message_count=2 AND EXISTS(SELECT FROM link WHERE id=$3)
			 AND EXISTS(SELECT FROM message WHERE id=$4) AND EXISTS(SELECT FROM room_agent_reply WHERE room_id=b.room_id)
			 AND EXISTS(SELECT FROM read_marker WHERE room_id=b.room_id)
			 AND NOT EXISTS(SELECT FROM message WHERE scope_id=b.room_id AND sender_id=b.agent_id)
			 FROM room_agent b JOIN room r ON r.id=b.room_id JOIN ai_invocation i ON i.id=$2 WHERE b.room_id=$1`,
				room, original, locator, message).Scan(&rolledBack))
			require.True(t, rolledBack)
		})
	}
	// Each reset keeps the chat and adds one notice from the VC, counted like any message.
	for resets := 1; resets <= 2; resets++ {
		reply := reset(ctx, handler, user, room)
		require.NotContains(t, reply, `"errors"`)
		require.Contains(t, reply, `"id":"`+room.String()+`","messageCount":`+strconv.Itoa(2+resets)+`,"lastMessageAt":"`)
		var kept bool
		var notices int
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM message WHERE id=$2)
		 AND EXISTS(SELECT FROM message WHERE scope_id=$1 AND media_file_id=$4 AND media_locator_id=$5)
		 AND EXISTS(SELECT FROM file WHERE id=$4) AND EXISTS(SELECT FROM link WHERE id=$5)
		 AND (SELECT sender_id=$3 FROM message WHERE scope_id=$1 ORDER BY origin_server_ts DESC LIMIT 1),
		 (SELECT count(*) FROM message WHERE scope_id=$1 AND sender_id=$3 AND payload->>'text_type'='notice'
		   AND payload->>'body'=$6 AND reply_root_id IS NULL AND relation_id IS NULL)::int`,
			room, message, agent, file, locator, app.ConversationResetNotice).Scan(&kept, &notices))
		require.True(t, kept, "the reset keeps the messages and their media, and its notice comes last")
		require.Equal(t, resets, notices, "each reset posts exactly one notice from the VC")
		var vcMessages int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND sender_id=$2`, room, agent).Scan(&vcMessages))
		require.Equal(t, resets, vcMessages)
	}
	assertGuidanceContextWasReset(t, pool, room, user, agent, account, original)
	t.Run("cancel the result read", func(t *testing.T) {
		traced, requestCtx, trace := resetInterruptedAt(t, pool, "ReadSubtreePage")
		handler := resetConversationHandler(traced, &app.ConversationResetService{Repository: traced})
		reply := reset(requestCtx, handler, user, room)
		require.True(t, trace.fired)
		require.Contains(t, reply, `"errors"`)
		var existingRoom uuid.UUID
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT id FROM room WHERE id=$1`, room).Scan(&existingRoom))
		require.Equal(t, room, existingRoom)
	})
}

func resetConversationUser(t *testing.T, pool *pgxpool.Pool) (id, account uuid.UUID) {
	t.Helper()
	handle := "reset-" + uuid.NewString()[:8]
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
	 FROM create_user_graph($1,$2,'Reset','Witness','Reset Witness') g`, handle, handle+"@example.test").Scan(&id, &account))
	return id, account
}

func resetConversationRoom(t *testing.T, pool *pgxpool.Pool, user, peer uuid.UUID) uuid.UUID {
	t.Helper()
	var room uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('room',e.id,NULL,NULL,p_created_by=>$1,
	 p_detail=>jsonb_build_object('kind','direct','pair_key',conversation_pair($1,$2))) FROM entity e WHERE e.entity_type='messaging'`, user, peer).Scan(&room))
	_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,issued_by) VALUES($1,$3,'admin',$1),($2,$3,'admin',$1)`, user, peer, room)
	require.NoError(t, err)
	return room
}

func assertGuidanceContextWasReset(t *testing.T, pool *pgxpool.Pool, room, user, agent, account, original uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	var cleared bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT b.external_ref IS NULL AND b.reset_at IS NOT NULL AND i.status='failed'
	 AND i.created_at<=b.reset_at
	 AND NOT EXISTS(SELECT FROM room_agent_reply WHERE room_id=b.room_id)
	 AND EXISTS(SELECT FROM read_marker WHERE room_id=b.room_id)
	 FROM room_agent b JOIN ai_invocation i ON i.id=$2 WHERE b.room_id=$1`, room, original).Scan(&cleared))
	require.True(t, cleared)
	var lateInvocation, newInvocation uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status,created_at)
	SELECT uuidv7(),$1,$2,'query',$3,$4,'running',reset_at FROM room_agent WHERE room_id=$3
	RETURNING id`, agent, user, room, account).Scan(&lateInvocation))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
	VALUES(uuidv7(),$1,$2,'query',$3,$4,'running') RETURNING id`, agent, user, room, account).Scan(&newInvocation))
	for id, want := range map[uuid.UUID]int64{original: 0, lateInvocation: 0, newInvocation: 1} {
		tag, err := pool.Exec(ctx, `UPDATE room_agent binding SET external_ref='new-context'
		 FROM ai_invocation i WHERE i.id=$1 AND i.target_id=binding.room_id AND i.agent_id=binding.agent_id
		   AND i.status='running' AND (binding.reset_at IS NULL OR i.created_at>binding.reset_at)`, id)
		require.NoError(t, err)
		require.Equal(t, want, tag.RowsAffected())
	}
}

func addResetConversationMedia(t *testing.T, pool *pgxpool.Pool, room, user uuid.UUID, timestamp int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	file, locator := uuid.New(), uuid.New()
	digest := sha256.Sum256(file[:])
	_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, digest[:], file.String())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO file(id,bucket_id,owner_entity_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
	 VALUES($1,entity_bucket($2),$2,$3,'image/png',1,'attachment.png','{"format":"png","format_version":1}',$4,'attached')`, file, room, digest[:], user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by)
	 VALUES($1,$2,link_protocol_role('mxc'),'mxc://reset.test/'||$1::uuid::text,$3,$4)`, locator, room, file, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload,media_file_id,media_locator_id)
	 SELECT $1,id,$2,$5,'{"body":"attachment.png"}',$3,$4 FROM attribute_type WHERE namespace='native' AND name='media'`, room, user, file, locator, timestamp)
	require.NoError(t, err)
	return file, locator
}

func resetConversationHandler(store *postgres.Store, service *app.ConversationResetService) http.Handler {
	boot := &app.BootService{Repository: store, Reader: &app.SubtreeService{Repository: store}}
	services := &app.Services{Boot: boot, ConversationReset: service}
	return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	}), true, false)
}

type resetCancelTracer struct {
	query  string
	cancel context.CancelFunc
	fired  bool
}

func (t *resetCancelTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: "+t.query+" ") {
		t.fired = true
		t.cancel()
	}
	return ctx
}

func (*resetCancelTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func resetInterruptedAt(t *testing.T, pool *pgxpool.Pool, stage string) (*postgres.Store, context.Context, *resetCancelTracer) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	trace := &resetCancelTracer{query: stage, cancel: cancel}
	configuration := pool.Config()
	configuration.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	return postgres.NewStore(pgscope.New(traced), config.CorePolicy{}), ctx, trace
}
