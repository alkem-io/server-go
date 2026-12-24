package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestVCTransitionRollsBackWhenKnownInvocationDisappears(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	transition := sqlc.TransitionVCInvocationParams{
		ID: uuid.New(), Agent: system, Sender: system, Room: system, Account: system, RequestedAt: time.Now(),
		CurrentStatus: "pending", NextStatus: "failed",
	}
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,created_at)
	 VALUES($1,$2,$2,'query',$2,$2,$3)`, transition.ID, system, transition.RequestedAt)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM ai_invocation WHERE id=$1`, transition.ID)
	require.NoError(t, err)

	err = writeOnly(ctx, store, func(ctx context.Context, bound *BoundStore) error {
		_, err := transitionVCInvocation(ctx, bound, transition)
		return err
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	var exists bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_invocation WHERE id=$1)`, transition.ID).Scan(&exists))
	require.False(t, exists)
}

// The history read takes a conversation's latest messages after its reset, or a thread's root and replies, by key.
func TestVCHistoryReadsByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	agent := uuid.Must(uuid.NewV7())
	rooms := map[string]uuid.UUID{}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'virtual_contributor',platform_id(),$2)`, agent, system)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO agent(id,entity_type,kind,status,listed,discovery_scope) VALUES($1,'virtual_contributor','vc','ready',false,'public')`, agent)
	require.NoError(t, err)
	for _, kind := range []string{"direct", "comments"} {
		var room uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by)
		 SELECT 'room',id,$1 FROM entity WHERE entity_type='messaging' AND parent_id=platform_id() RETURNING id`, system).Scan(&room))
		_, err = tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,$2)`, room, kind)
		require.NoError(t, err)
		rooms[kind] = room
	}
	_, err = tx.Exec(ctx, `INSERT INTO room_agent(room_id,agent_id,reset_at) VALUES($1,$2,to_timestamp(2.5/1000))`, rooms["direct"], agent)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	ts := int64(1)
	send := func(room uuid.UUID, body string, root *uuid.UUID) uuid.UUID {
		ts++
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,payload)
		 SELECT $1,$2,id,$3,$4,jsonb_build_object('body',$5::text) FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text'
		 RETURNING id`, room, ts, system, root, body).Scan(&id))
		return id
	}
	read := func(message uuid.UUID) []app.VCHistoryTurn {
		history, err := writeValue(ctx, store, func(ctx context.Context, bound *BoundStore) ([]app.VCHistoryTurn, error) {
			return readVCHistory(ctx, bound, message, agent, true)
		})
		require.NoError(t, err)
		return history
	}
	send(rooms["direct"], "before the reset", nil)
	after := send(rooms["direct"], "after the reset", nil)
	require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "after the reset"}}, read(after))
	root := send(rooms["comments"], "root", nil)
	send(rooms["comments"], "elsewhere", nil)
	reply := send(rooms["comments"], "reply", &root)
	require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "root"}, {Role: "human", Content: "reply"}}, read(reply))
}
