package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeCommentsReadCurrentMessages(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), config.DefaultCorePolicy())
	service := &app.NativeCommentsService{Repository: store}
	room, author, member := modelRoom(t, pool)
	otherRoom, outsider, _ := modelRoom(t, pool)
	ctx := conversationCreateActor(t.Context(), member)
	write := func(scope, actor uuid.UUID, kind, txn, payload string, target *uuid.UUID) uuid.UUID {
		t.Helper()
		var relation *string
		if target != nil {
			relation = &kind
		}
		id, err := writeModelMessage(pool, modelMessageWrite{actor: actor, scope: scope, kind: kind, txn: txn,
			body: payload, target: target, relation: relation})
		require.NoError(t, err)
		return id
	}
	body := func(text string) string { return fmt.Sprintf(`{"body":%q,"refs":{"actors":[],"subjects":[]}}`, text) }
	original := write(room, author, "text", "create", body("original"), nil)
	ref := app.NativeMessageRef{RoomID: room, MessageID: original}
	companion := app.NativeMessageRef{RoomID: room, MessageID: write(room, author, "text", "companion", body("companion"), nil)}
	other := app.NativeMessageRef{RoomID: otherRoom, MessageID: write(otherRoom, outsider, "text", "create", body("other"), nil)}
	mismatch := app.NativeMessageRef{RoomID: room, MessageID: other.MessageID}
	read := func(refs ...app.NativeMessageRef) map[app.NativeMessageRef]app.CurrentMessage {
		t.Helper()
		var result map[app.NativeMessageRef]app.CurrentMessage
		require.NoError(t, store.WithReadScope(ctx, func(ctx context.Context) error {
			stats := new(app.SQLStats)
			var err error
			result, err = service.ReadCurrentMessages(app.WithSQLStats(ctx, stats), refs)
			sends, _ := stats.Snapshot()
			require.Equal(t, 1, sends, "message and room counts must not add SQL sends")
			return err
		}))
		return result
	}
	result := read(ref, ref, companion, other, mismatch)
	require.Len(t, result, 2, "one entry per pair, withholding unreadable or mismatched messages")
	require.JSONEq(t, body("original"), string(result[ref].Payload))
	require.JSONEq(t, body("companion"), string(result[companion].Payload))

	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,parent_id,'member' FROM entity WHERE id=$2`, member, otherRoom)
	require.NoError(t, err)
	result = read(ref, other)
	require.Len(t, result, 2)
	require.JSONEq(t, body("other"), string(result[other].Payload))

	write(room, author, "replace", "edit-one", body("older edit"), &original)
	latest := write(room, author, "replace", "edit-two", body("latest edit"), &original)
	require.JSONEq(t, body("latest edit"), string(read(ref)[ref].Payload))
	const redaction = `{"refs":{"actors":[],"subjects":[]}}`
	write(room, author, "redaction", "redact-edit", redaction, &latest)
	require.JSONEq(t, body("older edit"), string(read(ref)[ref].Payload))
	write(room, author, "redaction", "redact-original", redaction, &original)
	result = read(ref, app.NativeMessageRef{RoomID: room, MessageID: latest})
	require.Equal(t, map[app.NativeMessageRef]app.CurrentMessage{ref: {Redacted: true}}, result)

	_, err = service.ReadCurrentMessages(t.Context(), []app.NativeMessageRef{ref})
	require.ErrorIs(t, err, domain.ErrForbidden)
	result, err = service.ReadCurrentMessages(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, result)
	t.Run("a statement failure refuses the entire batch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		trace := &c3Step4CancelQuery{needle: "-- name: NativeCurrentMessages ", cancel: cancel}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = trace
		traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(traced.Close)
		service := &app.NativeCommentsService{Repository: NewStore(pgscope.New(traced), config.DefaultCorePolicy())}
		result, err := service.ReadCurrentMessages(ctx, []app.NativeMessageRef{ref, companion})
		require.True(t, trace.fired.Load())
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, result)
	})
}
