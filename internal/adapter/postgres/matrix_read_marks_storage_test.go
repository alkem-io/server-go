package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func readMarkerTexts(t *testing.T, pool *pgxpool.Pool, room, author uuid.UUID, n int) []uuid.UUID {
	t.Helper()
	texts := make([]uuid.UUID, n+1)
	for i := 1; i <= n; i++ {
		require.NoError(t, pool.QueryRow(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, 10*i, author).Scan(&texts[i]))
	}
	return texts
}

// A read marker key keeps one read_marker row. A write on a newer target moves it in place, sets tx again so a position
// sees the move, and wakes the room's syncs, or its reader's for a private marker; a write on the same or an older
// target leaves it. Nothing is written to message. A conversation reset removes the room's markers with its timeline.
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
	texts := readMarkerTexts(t, pool, room, author, 3)
	viewerCtx := conversationCreateActor(ctx, viewer)
	controls, kinds, err := store.MatrixReadMarks(viewerCtx)
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}
	write := func(wire string, target uuid.UUID) app.MessageWriteOutcome {
		t.Helper()
		payload := `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`
		if wire == "m.fully_read" {
			payload = `{"refs":{"actors":[],"subjects":[]}}`
		}
		results, err := service.QueueState(viewerCtx, []app.MessageWrite{{ScopeID: room, KindID: kinds[wire],
			RelationID: &target, Payload: json.RawMessage(payload)}})
		require.NoError(t, err)
		require.Len(t, results, 1)
		return results[0].Outcome
	}
	type row struct {
		Rows     int
		Target   uuid.UUID
		TargetTS int64
		Read     time.Time
		Tx       string
	}
	stored := func(kind string) row {
		t.Helper()
		var r row
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int, (array_agg(target_id))[1], max(target_ts), max(read_at),
 max(tx::text) FROM read_marker WHERE room_id=$1 AND reader_id=$2 AND kind=$3`, room, viewer, kind).
			Scan(&r.Rows, &r.Target, &r.TargetTS, &r.Read, &r.Tx))
		return r
	}

	for _, wire := range []string{"m.read", "m.read.private", "m.fully_read"} {
		require.Equal(t, app.MessageInserted, write(wire, texts[2]))
	}
	first := stored("receipt")
	require.Equal(t, row{Rows: 1, Target: texts[2], TargetTS: 20, Read: first.Read, Tx: first.Tx}, first)
	for _, older := range []uuid.UUID{texts[1], texts[2]} {
		require.Equal(t, app.MessageUnchanged, write("m.read", older), "the same or an older target leaves the marker")
	}
	require.Equal(t, first, stored("receipt"))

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

	require.Equal(t, app.MessageInserted, write("m.read", texts[3]))
	require.Equal(t, room.String(), woken(), "a moved public receipt wakes its room")
	moved := stored("receipt")
	require.Equal(t, 1, moved.Rows, "the key's row moves; no row is added")
	require.Equal(t, texts[3], moved.Target)
	require.Equal(t, int64(30), moved.TargetTS)
	require.True(t, moved.Read.After(first.Read), "the receipt's time is the move's")
	require.NotEqual(t, first.Tx, moved.Tx, "the move is written by its own transaction")
	for _, wire := range []string{"m.read.private", "m.fully_read"} {
		require.Equal(t, app.MessageInserted, write(wire, texts[3]))
		require.Equal(t, viewer.String(), woken(), "a moved "+wire+" wakes its reader")
	}
	var messageMarkers int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND relation_kind IN ('receipt','fully_read')`,
		room).Scan(&messageMarkers))
	require.Zero(t, messageMarkers, "markers are not message rows")

	delta, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, &since, false)
	require.NoError(t, err)
	require.Len(t, delta[room], 3, "a position shows the three moved markers")
	full, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Equal(t, delta, full)
	for _, rec := range full[room] {
		require.Equal(t, texts[3], *rec.RelationID)
		require.Equal(t, viewer, *rec.SenderID)
		require.True(t, stored(rec.Kind).Read.Equal(rec.CreatedAt), "a receipt's time is its last move")
		switch rec.Kind {
		case "receipt":
			require.Nil(t, rec.OwnerActorID)
			require.JSONEq(t, `{"category":"unthreaded"}`, string(rec.Payload))
		case "private_receipt":
			require.Equal(t, viewer, *rec.OwnerActorID)
			require.Equal(t, "m.read.private", rec.WireType)
		case "fully_read":
			require.Equal(t, "account_data", rec.Channel)
			require.Equal(t, "m.fully_read", *rec.StateKey)
		}
	}
	authorMarks, err := store.ReadMatrixRoomMarkers(conversationCreateActor(ctx, author), []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, authorMarks[room], 1, "another member sees only the public receipt")
}

// Migration 0046 moves, for each read_marker key, the row the reads before it returned as current: a row a reader can
// return, then the newest target, then the newest row, with its time and writing transaction. A receipt without a
// category, imported before receipts carried a thread, is unthreaded and shares the key of its reader's other
// unthreaded receipts. It leaves no marker in message. A later write moves the copied row.
func TestMatrixReadMarkerHistoryMovesToItsTable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	texts := readMarkerTexts(t, pool, room, author, 5)
	// The schema before 0046, and history as its writer kept it: one row per move, and a concurrent write's newer row on
	// an older target.
	_, err = pool.Exec(ctx, `DROP TABLE read_marker;
CREATE INDEX idx_message_private_state ON message(owner_actor_id,scope_id,kind_id,state_key,origin_server_ts DESC)
  WHERE owner_actor_id IS NOT NULL AND state_key IS NOT NULL`)
	require.NoError(t, err)
	history := []struct {
		Kind, Category string
		Sender, Owner  *uuid.UUID
		Target, Offset int
	}{
		{"receipt", "unthreaded", &viewer, nil, 1, 1},
		{"receipt", "unthreaded", &viewer, nil, 3, 1},
		{"receipt", "unthreaded", &viewer, nil, 2, 17}, // newer row (37) than the target-3 row (31), older target
		{"receipt", "", &viewer, nil, 2, 18},           // no category: unthreaded, the newest row (38), older target
		{"receipt", "unthreaded", &author, nil, 2, 3},  // two old keys, one new key: the newer receipt below wins
		{"receipt", "", &author, nil, 4, 5},            // no category, newer target and newer row
		{"receipt", "main", &viewer, nil, 4, 2},
		{"private_receipt", "unthreaded", &viewer, &viewer, 2, 2},
		{"private_receipt", "unthreaded", &viewer, &viewer, 4, 3},
		{"fully_read", "", &viewer, &viewer, 4, 4},
		{"receipt", "unthreaded", &outsider, nil, 5, 4},
		{"receipt", "unthreaded", nil, nil, 5, 5}, // no reader returns a senderless receipt
	}
	for _, mark := range history {
		relation, key := "receipt", "m.read|"+mark.Category
		switch mark.Kind {
		case "fully_read":
			relation, key = "fully_read", "m.fully_read"
		case "private_receipt":
			key = "m.read.private|" + mark.Category
		default:
			reader := outsider
			if mark.Sender != nil {
				reader = *mark.Sender
			}
			key = reader.String() + "|" + key
		}
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,payload)
 SELECT target.scope_id,target.origin_server_ts+$1,t.id,$2,$3,$4,target.id,$5,
  CASE WHEN $5='fully_read' OR $8='' THEN '{"refs":{"actors":[],"subjects":[]}}'::jsonb
       ELSE jsonb_build_object('category',$8::text,'refs','{"actors":[],"subjects":[]}'::jsonb) END
 FROM message target CROSS JOIN attribute_type t
 WHERE target.id=$6 AND t.namespace='native' AND t.kind='message' AND t.name=$7`,
			mark.Offset, mark.Sender, mark.Owner, key, relation, texts[mark.Target], mark.Kind, mark.Category)
		require.NoError(t, err)
	}
	type current struct {
		Room, Reader   uuid.UUID
		Kind, Category string
		Target         uuid.UUID
		TargetTS       int64
		Read           time.Time
		Tx             string
	}
	// The current row per read_marker key, chosen as the reads before 0046 chose it.
	rows, err := pool.Query(ctx, `SELECT DISTINCT ON (m.scope_id,t.name,reader,category)
  m.scope_id, reader, t.name, category, m.relation_id, target.origin_server_ts, m.created_at, m.tx::text
 FROM message m JOIN attribute_type t ON t.id=m.kind_id
 JOIN message target ON target.scope_id=m.scope_id AND target.id=m.relation_id
 CROSS JOIN LATERAL (SELECT COALESCE(m.owner_actor_id,m.sender_id) reader, COALESCE(m.payload->>'category','unthreaded') category) k
 WHERE m.scope_id=$1 AND m.relation_kind IN ('receipt','fully_read') AND reader IS NOT NULL
 ORDER BY m.scope_id,t.name,reader,category,target.origin_server_ts DESC,m.origin_server_ts DESC`, room)
	require.NoError(t, err)
	expected, err := pgx.CollectRows(rows, pgx.RowToStructByPos[current])
	require.NoError(t, err)
	require.Len(t, expected, 6)

	body, err := migrations.FS.ReadFile("0046_read_markers_one_row_per_key.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(body))
	require.NoError(t, err)

	rows, err = pool.Query(ctx, `SELECT room_id,reader_id,kind,category,target_id,target_ts,read_at,tx::text FROM read_marker`)
	require.NoError(t, err)
	moved, err := pgx.CollectRows(rows, pgx.RowToStructByPos[current])
	require.NoError(t, err)
	require.ElementsMatch(t, expected, moved, "each key keeps exactly its current row, its time and its transaction")
	type key struct {
		Reader         uuid.UUID
		Kind, Category string
	}
	winners := make(map[key]uuid.UUID, len(moved))
	for _, row := range moved {
		winners[key{row.Reader, row.Kind, row.Category}] = row.Target
	}
	require.Equal(t, map[key]uuid.UUID{
		{viewer, "receipt", "unthreaded"}:         texts[3], // the newest target, not the newest rows (texts[2])
		{author, "receipt", "unthreaded"}:         texts[4],
		{viewer, "receipt", "main"}:               texts[4],
		{viewer, "private_receipt", "unthreaded"}: texts[4],
		{viewer, "fully_read", "unthreaded"}:      texts[4],
		{outsider, "receipt", "unthreaded"}:       texts[5],
	}, winners, "each key moves the target the fixture's history makes current")
	var messageMarkers int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE relation_kind IN ('receipt','fully_read')`).
		Scan(&messageMarkers))
	require.Zero(t, messageMarkers)

	viewerCtx := conversationCreateActor(ctx, viewer)
	marks, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, marks[room], 6, "the viewer's four keys and the author's and the outsider's public receipts")
	controls, kinds, err := store.MatrixReadMarks(viewerCtx)
	require.NoError(t, err)
	results, err := (&app.NativeMessageService{Controls: controls}).QueueState(viewerCtx, []app.MessageWrite{{ScopeID: room,
		KindID: kinds["m.read"], RelationID: &texts[5],
		Payload: json.RawMessage(`{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`)}})
	require.NoError(t, err)
	require.Equal(t, app.MessageInserted, results[0].Outcome, "a write after 0046 moves the copied row")
	var count int
	var target uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int, (array_agg(target_id))[1] FROM read_marker
 WHERE room_id=$1 AND reader_id=$2 AND kind='receipt' AND category='unthreaded'`, room, viewer).Scan(&count, &target))
	require.Equal(t, 1, count)
	require.Equal(t, texts[5], target)
}
