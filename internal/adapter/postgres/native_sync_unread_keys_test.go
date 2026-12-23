package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// An unread count reads the reader's own receipts by key, never the room's whole receipt history: not the other
// members' receipts, nor the reader's older ones. A key's current receipt is still the one on its newest target, also
// when a concurrent write left a newer row on an older target.
func TestNativeSyncUnreadReadsOnlyTheReadersReceiptKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	create := func(creator, peer uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, creator),
			app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
		require.NoError(t, err)
		return room
	}
	room, quiet, other := create(author, viewer), create(viewer, outsider), create(author, outsider)
	text := func(room, sender uuid.UUID, at int64, root *uuid.UUID, body string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,payload)
 SELECT $1,$2,id,$3,$4,$5::jsonb||'{"refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, at, sender, root, body).Scan(&id))
		return id
	}
	// Other rooms hold most messages, as in production: one room's rows are a small share of the table.
	_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,n,t.id,$2,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM generate_series(1,30000) n CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'`,
		other, author)
	require.NoError(t, err)
	// Text i is stamped 10*i, so a room's rows keep distinct times and each receipt lands just after its target.
	const history = 320
	texts := make([]uuid.UUID, history+1)
	for i := 1; i <= history; i++ {
		body := `{"body":"message"}`
		if i == history {
			body = fmt.Sprintf(`{"body":"message","mentions":{"actors":[%q]}}`, viewer)
		}
		texts[i] = text(room, author, int64(10*i), nil, body)
	}
	root := texts[305]
	replies := []uuid.UUID{
		text(room, author, 3055, &root, `{"body":"reply"}`),
		text(room, author, 3065, &root, `{"body":"reply"}`),
		text(room, author, 3075, &root, `{"body":"reply"}`),
	}
	text(room, viewer, 3205, nil, `{"body":"own message"}`)
	for i := 1; i <= 5; i++ {
		text(quiet, outsider, int64(10*i), nil, `{"body":"message"}`)
	}
	// receipt stores one public receipt per target, offset after the target's time as the write path stamps it.
	receipt := func(sender uuid.UUID, category string, offset int64, targets ...uuid.UUID) {
		t.Helper()
		var root *uuid.UUID
		if id, ok := strings.CutPrefix(category, "root:"); ok {
			parsed := uuid.MustParse(id)
			root = &parsed
		}
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,state_key,relation_id,relation_kind,reply_root_id,payload)
 SELECT target.scope_id,target.origin_server_ts+$1,t.id,$2::uuid,$2::uuid::text||'|m.read|'||$3::text,target.id,'receipt',$4::uuid,
  jsonb_build_object('category',$3::text,'refs',jsonb_build_object('actors','[]'::jsonb,'subjects','[]'::jsonb))
 FROM message target CROSS JOIN attribute_type t
 WHERE target.id=ANY($5::uuid[]) AND t.namespace='native' AND t.kind='message' AND t.name='receipt'`,
			offset, sender, category, root, targets)
		require.NoError(t, err)
	}
	receipt(viewer, "unthreaded", 1, texts[1:301]...)
	receipt(author, "unthreaded", 2, texts[1:301]...)
	receipt(viewer, "main", 3, texts[1:311]...)
	receipt(viewer, "root:"+root.String(), 1, replies[1])
	// A concurrent write can leave a newer row on an older target: the main receipt stays on text 310, where a read of
	// the key's newest row alone would count text 310 as unread.
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,state_key,relation_id,relation_kind,payload)
 SELECT $1,5000,t.id,$2::uuid,$2::uuid::text||'|m.read|main',$3,'receipt',
  '{"category":"main","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='receipt'`, room, viewer, texts[309])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE message`)
	require.NoError(t, err)

	tx := activityViewerTx(t, pool, viewer, "force_custom_plan")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	probe := &cardMessagePlan{Tx: tx}
	// tree prints a plan's nodes; a failing run shows what the read did.
	tree := func(plan planNode) string {
		var out strings.Builder
		var walk func(planNode, int)
		walk = func(n planNode, depth int) {
			fmt.Fprintf(&out, "\n%s%s %s %s %s%s cond=%q filter=%q rows=%.0f loops=%.0f removed=%.0f",
				strings.Repeat("  ", depth), n.Relationship, n.Kind, n.Relation+n.CTE, n.Index, n.Subplan, n.IndexCond, n.Filter,
				n.Rows, n.loops(), n.Discarded)
			for _, kid := range n.Children {
				walk(kid, depth+1)
			}
		}
		walk(plan, 0)
		return out.String()
	}
	// readRows counts the message rows a plan read, the rows its scans rejected included.
	var readRows func(planNode) float64
	readRows = func(n planNode) float64 {
		var reads float64
		if n.Relation == "message" {
			reads = (n.Rows + n.Discarded + n.Rechecked) * n.loops()
		}
		for _, kid := range n.Children {
			reads += readRows(kid)
		}
		return reads
	}
	type count struct {
		Room, Thread  uuid.UUID
		Notifications int64
		Highlights    int64
	}
	read := func(byThread bool) []count {
		t.Helper()
		rows, err := sqlc.New(probe).NativeSyncUnread(ctx, sqlc.NativeSyncUnreadParams{
			Rooms: []uuid.UUID{room, quiet}, ByThread: byThread, Recipient: viewer, CallTypes: []string{"m.call.invite"},
		})
		require.NoError(t, err)
		t.Logf("unread plan (by thread %v):%s", byThread, tree(probe.plan))
		require.Less(t, readRows(probe.plan), float64(150), "by thread %v: the room's 912 receipt rows stay unread", byThread)
		counts := make([]count, len(rows))
		for i, row := range rows {
			counts[i] = count{row.RoomID, row.ThreadRoot, row.Notifications, row.Highlights}
		}
		return counts
	}
	// Main rows after the main receipt (texts 311 to 320, one mentioning the reader), thread replies after the
	// thread receipt (the third), and every row of the room the reader never read; never the reader's own message.
	require.ElementsMatch(t, []count{{room, uuid.Nil, 11, 1}, {quiet, uuid.Nil, 5, 0}}, read(false))
	require.ElementsMatch(t, []count{{room, uuid.Nil, 10, 1}, {room, root, 1, 0}, {quiet, uuid.Nil, 5, 0}}, read(true))

	var receipts int
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND relation_kind='receipt'`, room).Scan(&receipts)
	}))
	require.Equal(t, 912, receipts)
}
