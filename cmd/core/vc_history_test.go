package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The engine input carries the history of the engines that declare capabilities.history, legacy's four
// (ai.server.service.ts:188-290): the latest thirty messages, oldest first, the VC's own as the assistant's. A
// conversation's history is its room's, a direct chat's after its reset and without the reset's notice; outside
// conversations it is the asking message's reply thread, led by the commented post's description for expert and
// libra-flow. The other engines get none.
func TestVCInvocationHistory(t *testing.T) {
	// Serial: sets the environment for the test.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, _ := convOtherActor(t, pool, "vc-history-user", "VC history user")
	peer, _ := convOtherActor(t, pool, "vc-history-peer", "VC history peer")
	vc := testVCInvocationPersona(t, pool, user)
	service, _, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
	ts := int64(1000)
	send := func(room, sender uuid.UUID, body string, root *uuid.UUID) uuid.UUID {
		t.Helper()
		ts++
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,payload)
		 SELECT $1,$2,id,$3,$4,jsonb_build_object('body',$5::text) FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text'
		 RETURNING id`, room, ts, sender, root, body).Scan(&id))
		return id
	}
	ask := func(room, message uuid.UUID, engine string) []app.VCHistoryTurn {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE ai_persona SET engine=$2 WHERE id=(SELECT ai_persona_id FROM agent WHERE id=$1)`, vc, engine)
		require.NoError(t, err)
		invocation := app.VCInvocationID(message, vc)
		_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id)
		 SELECT $1,$2,$3,'query',$4,parent_id FROM entity WHERE id=$2 ON CONFLICT(id) DO NOTHING`, invocation, vc, user, room)
		require.NoError(t, err)
		input, err := service.Input(ctx, app.VCInvocationRef{InvocationID: invocation, MessageID: message})
		require.NoError(t, err)
		require.Equal(t, engine, input.Engine)
		return input.History
	}
	human := func(content string) app.VCHistoryTurn { return app.VCHistoryTurn{Role: "human", Content: content} }
	assistant := func(content string) app.VCHistoryTurn { return app.VCHistoryTurn{Role: "assistant", Content: content} }

	t.Run("group conversation", func(t *testing.T) {
		room := convRoom(t, pool, user, peer, false)
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
		require.NoError(t, err)
		send(room, user, "First question", nil)
		send(room, vc, "First answer", nil)
		send(room, peer, "A remark", nil)
		question := send(room, user, "Second question", nil)
		send(room, peer, "After the question", nil)
		want := []app.VCHistoryTurn{human("First question"), assistant("First answer"), human("A remark"), human("Second question")}
		for _, engine := range []string{"generic", "guidance", "expert", "libra-flow"} {
			require.Equal(t, want, ask(room, question, engine), engine)
		}
		require.Empty(t, ask(room, question, "openai-assistant"), "legacy sent no history to the assistant engine")
	})

	t.Run("direct conversation after its reset, thirty messages", func(t *testing.T) {
		room := convRoom(t, pool, user, vc, true)
		_, err := pool.Exec(ctx, `UPDATE credential SET actor_type='virtual_contributor' WHERE resource_id=$1 AND actor_id=$2`, room, vc)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO room_agent(room_id,agent_id) VALUES($1,$2)`, room, vc)
		require.NoError(t, err)
		send(room, user, "Forgotten question", nil)
		send(room, vc, "Forgotten answer", nil)
		store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
		require.NoError(t, store.ResetConversation(app.WithActor(ctx, app.ActorContext{Effective: user, Requester: user}), room))
		// Later messages follow the reset's notice and its clock.
		require.NoError(t, pool.QueryRow(ctx, `SELECT greatest(max(m.origin_server_ts),floor(extract(epoch FROM b.reset_at)*1000)::bigint)
		 FROM message m JOIN room_agent b ON b.room_id=m.scope_id WHERE m.scope_id=$1 GROUP BY b.reset_at`, room).Scan(&ts))
		first := send(room, user, "Message A", nil)
		require.Equal(t, []app.VCHistoryTurn{human("Message A")}, ask(room, first, "generic"),
			"neither the messages before the reset nor its notice")
		question := first
		for i := 1; i < 35; i++ {
			question = send(room, user, "Message "+string(rune('A'+i)), nil)
		}
		history := ask(room, question, "generic")
		require.Len(t, history, 30)
		require.Equal(t, human("Message F"), history[0])
		require.Equal(t, human("Message "+string(rune('A'+34))), history[29])
		require.Len(t, ask(room, question, "expert"), 29, "expert's description slot stays reserved; a conversation has none")
	})

	t.Run("comment thread with the post's description", func(t *testing.T) {
		var space, post, room uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'VC history space',
		 '{"parent_rights_policy":"inherit","visibility":"active"}'::jsonb,
		 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "vc-history-"+uuid.NewString()[:8], user).Scan(&space))
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
			 VALUES(create_entity_with_profile('post',$1,'vc-history-plan','Plan post',p_created_by=>$2),'text','text') RETURNING id`,
				space, user).Scan(&post); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE profile SET description='The plan, in one paragraph.',updated_at=now() WHERE entity_id=$1`, post); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
			 VALUES(create_entity_with_profile('room',$1,NULL,'Plan comments',p_created_by=>$2),'comments') RETURNING id`, post, user).Scan(&room)
		}))
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type) VALUES($1,$2,'member','virtual_contributor')`, vc, space)
		require.NoError(t, err)
		root := send(room, user, "Thread start", nil)
		send(room, peer, "Another thread", nil)
		send(room, vc, "Thread answer", &root)
		question := send(room, user, "Thread follow-up", &root)
		thread := []app.VCHistoryTurn{human("Thread start"), assistant("Thread answer"), human("Thread follow-up")}
		require.Equal(t, thread, ask(room, question, "guidance"))
		require.Equal(t, append([]app.VCHistoryTurn{human("The plan, in one paragraph.")}, thread...), ask(room, question, "libra-flow"))
	})
}
