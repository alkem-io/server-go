package postgres

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixRoomTagsRefuseMissingBindingAndInvalidStoredValue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, _ := creationTestActors(t, pool)
	viewerCtx := conversationCreateActor(ctx, viewer)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(viewerCtx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	const tag = "u.fixture"
	require.NoError(t, store.SetMatrixRoomTag(viewerCtx, room, tag, &app.MatrixRoomTag{}))
	value, err := store.ReadMatrixRoomTags(viewerCtx, room)
	require.NoError(t, err)
	require.JSONEq(t, `{"tags":{"u.fixture":{}}}`, string(value))

	anonymous := app.WithActor(ctx, app.ActorContext{Anonymous: true})
	value, err = store.ReadMatrixRoomTags(anonymous, room)
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Nil(t, value)
	require.ErrorIs(t, store.SetMatrixRoomTag(anonymous, room, tag, nil), domain.ErrForbidden)

	changeStored := func(value string) {
		t.Helper()
		changed, err := pool.Exec(ctx, `UPDATE entity_actor_attribute SET value=$3::jsonb
 WHERE entity_id=$1 AND actor_id=$1 AND state_key=$2
  AND attribute_type_id=(SELECT id FROM attribute_type WHERE namespace='native' AND name='room_tags' AND kind='actor_state')`,
			viewer, room.String(), value)
		require.NoError(t, err)
		require.EqualValues(t, 1, changed.RowsAffected())
	}
	changeStored(`{"tags":null}`)
	page, err := store.ReadConversationSync(viewerCtx, app.ConversationSyncRead{Room: &room, RoomTags: true})
	require.ErrorIs(t, err, domain.ErrInvalid, "invalid stored state must not become an empty tag update")
	require.Len(t, page.Rooms, 1)
	require.Empty(t, page.Rooms[0].TagData)
	require.ErrorIs(t, store.SetMatrixRoomTag(viewerCtx, room, tag, &app.MatrixRoomTag{}), domain.ErrInvalid)
	changeStored(`{"tags":{"u.fixture":{}}}`)
	require.ErrorIs(t, store.SetMatrixRoomTag(viewerCtx, room, "u.missing", nil), domain.ErrNotFound)

	changed, err := pool.Exec(ctx, `UPDATE attribute_type SET name='room_tags_unavailable'
 WHERE namespace='native' AND name='room_tags' AND kind='actor_state'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, changed.RowsAffected())
	value, err = store.ReadMatrixRoomTags(viewerCtx, room)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.Nil(t, value)
	require.ErrorIs(t, store.SetMatrixRoomTag(viewerCtx, room, tag, nil), domain.ErrKindUnbound)
	var persisted json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT value FROM entity_actor_attribute
 WHERE entity_id=$1 AND actor_id=$1 AND state_key=$2`, viewer, room.String()).Scan(&persisted))
	require.JSONEq(t, `{"tags":{"u.fixture":{}}}`, string(persisted))
}

func TestConcurrentMatrixRoomTagsPreserveBothDevicesChanges(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(t.Context(), viewer),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)

	for _, tc := range []struct {
		statement string
		tags      [2]string
		expected  string
	}{
		{"CreateMatrixActorState", [2]string{"u.first", "u.second"}, `{"tags":{"u.first":{},"u.second":{}}}`},
		{"UpdateNativeRoomTags", [2]string{"u.third", "u.fourth"}, `{"tags":{"u.first":{},"u.second":{},"u.third":{},"u.fourth":{}}}`},
	} {
		t.Run(tc.statement, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			trace := &matrixTagWriteBarrier{statement: tc.statement, ready: make(chan struct{})}
			cfg := pool.Config()
			cfg.ConnConfig.Tracer = trace
			traced, err := pgxpool.NewWithConfig(ctx, cfg)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			writer := registeredStore(t, pgscope.New(traced))
			actor := conversationCreateActor(ctx, viewer)
			var writes errgroup.Group
			for _, tag := range tc.tags {
				writes.Go(func() error {
					return writer.SetMatrixRoomTag(actor, room, tag, &app.MatrixRoomTag{})
				})
			}
			require.NoError(t, writes.Wait())
			got, err := store.ReadMatrixRoomTags(actor, room)
			require.NoError(t, err)
			require.JSONEq(t, tc.expected, string(got))
		})
	}
}

type matrixTagWriteBarrier struct {
	statement string
	ready     chan struct{}
	writers   atomic.Int32
}

func (b *matrixTagWriteBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == b.statement {
		switch b.writers.Add(1) {
		case 1:
			select {
			case <-b.ready:
			case <-ctx.Done():
			}
		case 2:
			close(b.ready)
		}
	}
	return ctx
}

func (*matrixTagWriteBarrier) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestMatrixRoomTagCanBeRemovedAfterTheRoomBecomesUnreadable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, _ := creationTestActors(t, pool)
	viewerCtx := conversationCreateActor(ctx, viewer)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(viewerCtx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	require.NoError(t, store.SetMatrixRoomTag(viewerCtx, room, app.MatrixMutedTag, &app.MatrixRoomTag{}))
	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, viewer, room)
	require.NoError(t, err)

	require.ErrorIs(t, store.SetMatrixRoomTag(viewerCtx, room, "u.other", &app.MatrixRoomTag{}), domain.ErrForbidden)
	require.NoError(t, store.SetMatrixRoomTag(viewerCtx, room, app.MatrixMutedTag, nil), "a stale mute can still be removed")
	var tags json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT value FROM entity_actor_attribute WHERE entity_id=$1 AND actor_id=$1 AND state_key=$2`, viewer, room.String()).Scan(&tags))
	require.JSONEq(t, `{"tags":{}}`, string(tags))
}
