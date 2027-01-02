package postgres

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// An unread count reads the reader's own receipts by key, never the room's other receipts: in a busy room every other
// member's receipt is a key of its own.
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
	// Other rooms hold most messages and markers, as in production: one room's rows are a small share of each table.
	_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,n,t.id,$2,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM generate_series(1,30000) n CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'`,
		other, author)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT $1,gen_random_uuid(),'receipt','unthreaded',gen_random_uuid(),n FROM generate_series(1,30000) n`, other)
	require.NoError(t, err)
	// Text i is stamped 10*i, so a room's rows keep distinct times and each receipt lands just after its target.
	const last = 320
	texts := make([]uuid.UUID, last+1)
	for i := 1; i <= last; i++ {
		body := `{"body":"message"}`
		if i == last {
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
	// receipt stores a key's one public receipt with its target's time.
	receipt := func(reader uuid.UUID, category string, target uuid.UUID) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT target.scope_id,$1,'receipt',$2,target.id,target.origin_server_ts FROM message target WHERE target.id=$3`,
			reader, category, target)
		require.NoError(t, err)
	}
	receipt(viewer, "unthreaded", texts[300])
	receipt(author, "unthreaded", texts[300])
	receipt(viewer, "main", texts[310])
	receipt(viewer, "root:"+root.String(), replies[1])
	// Every other member's receipt is a key of its own.
	const members = 300
	_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT $1,gen_random_uuid(),'receipt','unthreaded',target.id,target.origin_server_ts
 FROM generate_series(1,$2::int) n JOIN message target ON target.scope_id=$1 AND target.origin_server_ts=10*n`, room, members)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE message, read_marker`)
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
	// readRows counts the message and read_marker rows a plan read, the rows its scans rejected included.
	var readRows func(planNode) float64
	readRows = func(n planNode) float64 {
		var reads float64
		if n.Relation == "message" || n.Relation == "read_marker" {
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
	rows, err := sqlc.New(probe).NativeSyncUnread(ctx, sqlc.NativeSyncUnreadParams{
		Rooms: []uuid.UUID{room, quiet}, Recipient: viewer, CallTypes: []string{"m.call.invite"},
	})
	require.NoError(t, err)
	t.Logf("unread plan:%s", tree(probe.plan))
	require.Less(t, readRows(probe.plan), float64(150), "the room's %d receipt keys stay unread", members+4)
	// fold sums the unread rows per room and, byThread, per lane, as the count does.
	fold := func(byThread bool) []count {
		t.Helper()
		totals := map[[2]uuid.UUID]count{}
		for _, row := range rows {
			key := [2]uuid.UUID{row.RoomID, row.ThreadRoot}
			if !byThread {
				key[1] = uuid.Nil
			}
			event, err := kind.DecodeStoredEvent(row.Kind, row.Payload)
			require.NoError(t, err)
			total := totals[key]
			total.Room, total.Thread, total.Notifications = key[0], key[1], total.Notifications+1
			if slices.Contains(event.Mentioned, viewer) {
				total.Highlights++
			}
			totals[key] = total
		}
		return slices.Collect(maps.Values(totals))
	}
	// Main rows after the main receipt (texts 311 to 320, one mentioning the reader), thread replies after the
	// thread receipt (the third), and every row of the room the reader never read; never the reader's own message.
	require.ElementsMatch(t, []count{{room, uuid.Nil, 11, 1}, {quiet, uuid.Nil, 5, 0}}, fold(false))
	require.ElementsMatch(t, []count{{room, uuid.Nil, 10, 1}, {room, root, 1, 0}, {quiet, uuid.Nil, 5, 0}}, fold(true))

	var receipts int
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM read_marker WHERE room_id=$1 AND kind='receipt'`, room).Scan(&receipts)
	}))
	require.Equal(t, members+4, receipts)
}
