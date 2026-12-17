package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The newest unredacted edit of an event is found by the event's own relation key. A thread root's replies and
// reactions are checked once, for its thread summary and annotations, never again to find its edit.
func TestConversationContextFindsTheNewestEditByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	room, author, member := modelRoom(t, pool)
	ctx := conversationCreateActor(t.Context(), member)
	body := func(text string) string { return fmt.Sprintf(`{"body":%q,"refs":{"actors":[],"subjects":[]}}`, text) }
	write := func(kind string, target *uuid.UUID, payload string) uuid.UUID {
		t.Helper()
		var relation *string
		if target != nil {
			relation = &kind
		}
		id, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: kind, txn: uuid.NewString(),
			body: payload, target: target, relation: relation})
		require.NoError(t, err)
		return id
	}
	root := write("text", nil, body("original"))
	const replies, reactions = 40, 20
	// the thread summary and the annotations check each reply and reaction once, whatever finds the edit
	const checkBound = replies + reactions + 10
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,relation_id,relation_kind,payload)
 SELECT $1,CASE WHEN t.name='text' THEN 1000 ELSE 5000 END+n,t.id,$2,CASE WHEN t.name='text' THEN $3::uuid END,CASE WHEN t.name='reaction' THEN $3::uuid END,
  CASE WHEN t.name='reaction' THEN 'reaction' END,
  CASE WHEN t.name='text' THEN $4::jsonb ELSE jsonb_build_object('key','k'||n,'refs','{"actors":[],"subjects":[]}'::jsonb) END
 FROM attribute_type t CROSS JOIN generate_series(1,$5::int) n
 WHERE t.namespace='native' AND t.kind='message' AND (t.name='text' OR t.name='reaction' AND n<=$6::int)`,
			room, author, root, body("reply"), replies, reactions)
		return err
	}))

	read := func() (replacement *app.MessageRecord, checks int64) {
		t.Helper()
		require.NoError(t, store.WithReadTransactionOptions(ctx, pgx.TxOptions{}, func(ctx context.Context, b *BoundStore) error {
			_, err := b.db.Exec(ctx, `SET LOCAL track_functions='all'`)
			require.NoError(t, err)
			redactionChecks := func() (n int64) {
				require.NoError(t, b.db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions
 WHERE funcname='message_redacted'`).Scan(&n))
				return n
			}
			before := redactionChecks()
			page, err := b.ReadConversationContext(ctx, app.RoomContextRequest{Room: room, Event: root})
			require.NoError(t, err)
			replacement, checks = page.Event.Replacement, redactionChecks()-before
			return nil
		}))
		return replacement, checks
	}
	replacement, checks := read()
	require.Nil(t, replacement, "an event nobody edited")
	require.LessOrEqual(t, checks, int64(checkBound))

	older := write("replace", &root, body("older edit"))
	newest := write("replace", &root, body("newest edit"))
	replacement, checks = read()
	require.NotNil(t, replacement)
	require.Equal(t, newest, replacement.ID)
	require.JSONEq(t, body("newest edit"), string(replacement.Payload))
	require.LessOrEqual(t, checks, int64(checkBound), "the edit lookup visits neither replies nor reactions")

	write("redaction", &newest, `{"refs":{"actors":[],"subjects":[]}}`)
	replacement, _ = read()
	require.NotNil(t, replacement)
	require.Equal(t, older, replacement.ID, "a redacted newest edit falls back to the previous one")
}

// The newest-edit lookup reads the event's edits through the relation index led by (relation, kind), so the reactions of
// the same event, newer than the edit or not, are never visited.
func TestNewestEditLookupNeverVisitsTheEventsReactions(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	room, author, member := modelRoom(t, pool)
	ctx := conversationCreateActor(t.Context(), member)
	body := `{"body":"x","refs":{"actors":[],"subjects":[]}}`
	root, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", txn: uuid.NewString(), body: body})
	require.NoError(t, err)
	replace := "replace"
	edit, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "replace", txn: uuid.NewString(), body: body,
		target: &root, relation: &replace})
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT $1,(SELECT max(origin_server_ts) FROM message WHERE scope_id=$1)+n,t.id,$2,$3,'reaction',jsonb_build_object('key','k'||n,'refs','{"actors":[],"subjects":[]}'::jsonb)
 FROM attribute_type t CROSS JOIN generate_series(1,300) n WHERE t.namespace='native' AND t.kind='message' AND t.name='reaction'`, room, author, root)
		return err
	}))
	_, err = pool.Exec(t.Context(), `ANALYZE message`)
	require.NoError(t, err)
	require.NoError(t, store.WithReadTransactionOptions(ctx, pgx.TxOptions{}, func(ctx context.Context, b *BoundStore) error {
		// the key is what finds the edit, not the planner's choice for a table this small
		_, err := b.db.Exec(ctx, `SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off`)
		require.NoError(t, err)
		found, err := b.q.NativeSyncLatestEdit(ctx, sqlc.NativeSyncLatestEditParams{RoomID: room, EventID: root})
		require.NoError(t, err)
		require.Equal(t, edit, found)
		var fetched int64
		require.NoError(t, b.db.QueryRow(ctx, `SELECT COALESCE(sum(idx_tup_fetch+seq_tup_read),0)::bigint FROM pg_stat_xact_user_tables
 WHERE relname='message'`).Scan(&fetched))
		require.LessOrEqual(t, fetched, int64(6), "the edit and its redaction probes, never the 300 reactions")
		return nil
	}))
}
