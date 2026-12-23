package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// A marker key keeps one row. A write on a newer target moves it in place, sets tx again so a position sees the move,
// and wakes the room's syncs, or the owner's for a private row; a write on the same or an older target leaves it.
func TestMatrixReadMarkerMovesForwardInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	texts := make([]uuid.UUID, 4)
	for i := 1; i <= 3; i++ {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, 10*i, author).Scan(&texts[i]))
	}
	viewerCtx := conversationCreateActor(ctx, viewer)
	controls, kinds, err := store.MatrixReadMarks(viewerCtx)
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}
	write := func(wire string, target uuid.UUID) app.MessageWriteResult {
		t.Helper()
		payload := `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`
		if wire == "m.fully_read" {
			payload = `{"refs":{"actors":[],"subjects":[]}}`
		}
		results, err := service.QueueState(viewerCtx, []app.MessageWrite{{ScopeID: room, KindID: kinds[wire],
			RelationID: &target, Payload: json.RawMessage(payload)}})
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.NotNil(t, results[0].RecordID)
		return results[0]
	}
	type row struct {
		Rows     int
		Target   uuid.UUID
		Received time.Time
	}
	stored := func(wire string) row {
		t.Helper()
		var r row
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int, (array_agg(relation_id))[1], max(created_at)
 FROM message WHERE scope_id=$1 AND kind_id=$2`, room, kinds[wire]).Scan(&r.Rows, &r.Target, &r.Received))
		return r
	}

	public := write("m.read", texts[2])
	require.Equal(t, app.MessageInserted, public.Outcome)
	private := write("m.read.private", texts[2])
	first := stored("m.read")
	for _, older := range []uuid.UUID{texts[1], texts[2]} {
		again := write("m.read", older)
		require.Equal(t, app.MessageUnchanged, again.Outcome, "the same or an older target leaves the marker")
		require.Equal(t, public.RecordID, again.RecordID)
	}
	require.Equal(t, first, stored("m.read"))

	var since string
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&since))
	listener, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer listener.Release()
	_, err = listener.Exec(ctx, `LISTEN native_stream`)
	require.NoError(t, err)
	woken := func() string {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		notice, err := listener.Conn().WaitForNotification(wait)
		require.NoError(t, err)
		return notice.Payload
	}

	moved := write("m.read", texts[3])
	require.Equal(t, app.MessageInserted, moved.Outcome)
	require.Equal(t, public.RecordID, moved.RecordID, "the key's row moves; no row is added")
	require.Equal(t, room.String(), woken(), "a moved public receipt wakes its room")
	now := stored("m.read")
	require.Equal(t, 1, now.Rows)
	require.Equal(t, texts[3], now.Target)
	require.True(t, now.Received.After(first.Received), "the receipt's time is the move's")
	movedPrivate := write("m.read.private", texts[3])
	require.Equal(t, private.RecordID, movedPrivate.RecordID)
	require.Equal(t, viewer.String(), woken(), "a moved private receipt wakes its owner")

	delta, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, &since, false)
	require.NoError(t, err)
	require.Len(t, delta[room], 2, "a position shows both moved receipts")
	for _, rec := range delta[room] {
		require.Equal(t, texts[3], *rec.RelationID)
	}
	full, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, full[room], 2)
}

// Migration 0045 keeps, for each marker key, exactly the row the reads before it returned as current: a row a reader
// can return first, then the newest target, then the newest row. A later write then moves that row.
func TestMatrixReadMarkerHistoryCollapsesToTheCurrentRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	texts := make([]uuid.UUID, 6)
	for i := 1; i <= 5; i++ {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, 10*i, author).Scan(&texts[i]))
	}
	// History as the writer kept it before 0045: one row per move, and a concurrent write's newer row on an older target.
	_, err = pool.Exec(ctx, `DROP INDEX idx_message_marker_key`)
	require.NoError(t, err)
	history := []struct {
		Kind, Key      string
		Sender, Owner  *uuid.UUID
		Target, Offset int
	}{
		{"receipt", viewer.String() + "|m.read|unthreaded", &viewer, nil, 1, 1},
		{"receipt", viewer.String() + "|m.read|unthreaded", &viewer, nil, 3, 1},
		{"receipt", viewer.String() + "|m.read|unthreaded", &viewer, nil, 2, 7}, // newer row, older target
		{"private_receipt", "m.read.private|unthreaded", &viewer, &viewer, 2, 2},
		{"private_receipt", "m.read.private|unthreaded", &viewer, &viewer, 4, 2},
		{"fully_read", "m.fully_read", &viewer, &viewer, 4, 3},
		{"receipt", outsider.String() + "|m.read|unthreaded", &outsider, nil, 5, 4},
		{"receipt", outsider.String() + "|m.read|unthreaded", nil, nil, 5, 5}, // no reader returns a senderless receipt
	}
	for _, mark := range history {
		relation := "receipt"
		if mark.Kind == "fully_read" {
			relation = "fully_read"
		}
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,payload)
 SELECT target.scope_id,target.origin_server_ts+$1,t.id,$2,$3,$4,target.id,$5,'{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}'
 FROM message target CROSS JOIN attribute_type t
 WHERE target.id=$6 AND t.namespace='native' AND t.kind='message' AND t.name=$7`,
			mark.Offset, mark.Sender, mark.Owner, mark.Key, relation, texts[mark.Target], mark.Kind)
		require.NoError(t, err)
	}
	// The current row per key as the reads before 0045 chose it.
	currentBefore := func() map[uuid.UUID]bool {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT DISTINCT ON (m.scope_id,m.kind_id,m.owner_actor_id,m.state_key) m.id
 FROM message m JOIN message target ON target.scope_id=m.scope_id AND target.id=m.relation_id
 WHERE m.scope_id=$1 AND m.relation_kind IN ('receipt','fully_read') AND (m.owner_actor_id IS NOT NULL OR m.sender_id IS NOT NULL)
 ORDER BY m.scope_id,m.kind_id,m.owner_actor_id,m.state_key,target.origin_server_ts DESC,m.origin_server_ts DESC`, room)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		set := map[uuid.UUID]bool{}
		for _, id := range ids {
			set[id] = true
		}
		return set
	}
	expected := currentBefore()
	require.Len(t, expected, 4)

	body, err := migrations.FS.ReadFile("0045_read_markers_one_row_per_key.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(body))
	require.NoError(t, err)

	rows, err := pool.Query(ctx, `SELECT id FROM message WHERE scope_id=$1 AND relation_kind IN ('receipt','fully_read')`, room)
	require.NoError(t, err)
	kept, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.Len(t, kept, 4, "one row per key")
	for _, id := range kept {
		require.True(t, expected[id], "the kept row is the one the reads returned as current")
	}

	viewerCtx := conversationCreateActor(ctx, viewer)
	controls, kinds, err := store.MatrixReadMarks(viewerCtx)
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}
	results, err := service.QueueState(viewerCtx, []app.MessageWrite{{ScopeID: room,
		KindID: kinds["m.read"], RelationID: &texts[5],
		Payload: json.RawMessage(`{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`)}})
	require.NoError(t, err)
	require.True(t, expected[*results[0].RecordID], "a write after 0045 moves the kept row")
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND relation_kind='receipt'
 AND state_key=$2`, room, viewer.String()+"|m.read|unthreaded").Scan(&count))
	require.Equal(t, 1, count)
}
