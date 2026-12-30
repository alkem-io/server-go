package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
)

type convPlanNode struct {
	Relation string         `json:"Relation Name"`
	Index    string         `json:"Index Name"`
	Rows     float64        `json:"Actual Rows"`
	Removed  float64        `json:"Rows Removed by Filter"`
	Loops    float64        `json:"Actual Loops"`
	Plans    []convPlanNode `json:"Plans"`
}

// convExaminedRows replays the named statement a route executed, with its binds and actor, under EXPLAIN ANALYZE in
// both plans PostgreSQL may run it with: the generic plan, as the pool runs it (plan_cache_mode=force_generic_plan),
// and the plan for these binds. It returns the message rows each scan examined in the worse of the two, by index ("" for
// a bitmap heap scan).
func convExaminedRows(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, sample convRequestSample, statement string) map[string]float64 {
	t.Helper()
	at := slices.IndexFunc(sample.queries, func(q pgx.TraceQueryStartData) bool {
		return strings.HasPrefix(q.SQL, "-- name: "+statement+" ")
	})
	require.NotEqual(t, -1, at, "the route runs %s", statement)
	query := sample.queries[at]
	binds := make([]string, len(query.Args))
	for i := range binds {
		binds[i] = fmt.Sprintf("$%d", i+1)
	}
	examined := map[string]float64{}
	var visit func(map[string]float64, convPlanNode)
	visit = func(rows map[string]float64, n convPlanNode) {
		if n.Relation == "message" {
			rows[n.Index] += (n.Rows + n.Removed) * n.Loops
		}
		for _, kid := range n.Plans {
			visit(rows, kid)
		}
	}
	for _, mode := range []string{"force_generic_plan", "force_custom_plan"} {
		var raw []byte
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), `SELECT set_config('app.actor',$1::text,true), set_config('app.requester',$1::text,true),
				set_config('plan_cache_mode',$2,true)`, actor, mode); err != nil {
				return err
			}
			if _, err := tx.Exec(t.Context(), "PREPARE examined_statement AS "+query.SQL); err != nil {
				return err
			}
			// EXECUTE takes no bind parameters: the simple protocol writes the route's binds into it as literals.
			err := tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE examined_statement("+strings.Join(binds, ",")+")",
				append([]any{pgx.QueryExecModeSimpleProtocol}, query.Args...)...).Scan(&raw)
			_, deallocated := tx.Exec(t.Context(), "DEALLOCATE examined_statement")
			return errors.Join(err, deallocated)
		}))
		var plans []struct{ Plan convPlanNode }
		require.NoError(t, json.Unmarshal(raw, &plans))
		rows := map[string]float64{}
		visit(rows, plans[0].Plan)
		t.Logf("%s, %s: message rows examined by scan %v", statement, mode, rows)
		if convSum(rows) >= convSum(examined) {
			examined = rows
		}
	}
	return examined
}

func convSum(rows map[string]float64) (total float64) {
	for _, n := range rows {
		total += n
	}
	return total
}

// testMatrixThreadAndRelationPages proves that the thread list and an event's relations read their page, not the room
// or the event's whole relation set, and serve every row once across pages, as the statements they replace did.
func testMatrixThreadAndRelationPages(t *testing.T, pool *pgxpool.Pool, router http.Handler, member, peer uuid.UUID,
	read func(path string) *http.Request,
) {
	t.Helper()
	ctx := t.Context()
	serve := func(path string) (events []string, next string, body map[string]json.RawMessage, sample convRequestSample) {
		t.Helper()
		r := read(path)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), convRequestSampleKey{}, &sample)))
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		var chunk []struct {
			ID string `json:"event_id"`
		}
		require.NoError(t, json.Unmarshal(body["chunk"], &chunk))
		for _, event := range chunk {
			events = append(events, event.ID)
		}
		if raw, ok := body["next_batch"]; ok {
			next = convJSONString(t, raw)
		}
		return events, next, body, sample
	}
	drain := func(path string) []string {
		t.Helper()
		var all []string
		for from := ""; ; {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			query := path
			if from != "" {
				query += sep + "from=" + url.QueryEscape(from)
			}
			events, next, _, _ := serve(query)
			all = append(all, events...)
			if next == "" {
				return all
			}
			require.Len(t, events, 500, "a page before the last is full")
			from = next
		}
	}
	oracle := func(sql string, args ...any) []string {
		t.Helper()
		rows, err := pool.Query(ctx, sql, args...)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		events := make([]string, len(ids))
		for i, id := range ids {
			events[i] = matrixclient.Event(id)
		}
		return events
	}
	insert := func(room uuid.UUID, statements ...string) {
		t.Helper()
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			for _, statement := range statements {
				if _, err := tx.Exec(ctx, statement, room, member, peer); err != nil {
					return err
				}
			}
			return nil
		}))
		_, err := pool.Exec(ctx, `ANALYZE message`) // the planner sees the fixture, as autovacuum shows it a live table
		require.NoError(t, err)
	}
	const fixture = `WITH k AS (SELECT name, id, $1::uuid AS room, $2::uuid AS member, $3::uuid AS peer
  FROM attribute_type WHERE namespace = 'native' AND kind = 'message')
INSERT INTO message(scope_id, origin_server_ts, kind_id, sender_id, reply_root_id, relation_id, relation_kind, owner_actor_id, payload)
SELECT $1, f.ts, k.id, f.sender, f.root, f.target, f.rel, f.owner,
       jsonb_build_object('body', 'page fixture', 'key', '👍', 'refs', jsonb_build_object('actors', jsonb_build_array(f.sender), 'subjects', '[]'::jsonb))
FROM k JOIN (`
	threadRoom := convRoom(t, pool, member, peer, false)
	// 600 roots, each answered right away and once more later in a shuffled order, 200 newer main-timeline messages,
	// a redacted newest answer on every 50th root and a private row on every 60th: 2,022 messages.
	insert(threadRoom,
		fixture+`SELECT 'text' AS kind, 10000 + 3 * i AS ts, CASE WHEN i % 10 = 0 THEN $2 ELSE $3 END::uuid AS sender,
  NULL::uuid AS root, NULL::uuid AS target, NULL::text AS rel, NULL::uuid AS owner FROM generate_series(1, 600) i
UNION ALL SELECT 'text', 30000 + i, $3::uuid, NULL, NULL, NULL, NULL FROM generate_series(1, 200) i) f ON f.kind = k.name`,
		fixture+`SELECT 'text' AS kind, r.origin_server_ts + 1 AS ts, $3::uuid AS sender, r.id AS root, NULL::uuid AS target,
  NULL::text AS rel, NULL::uuid AS owner FROM message r WHERE r.scope_id = $1 AND r.origin_server_ts < 30000
UNION ALL SELECT 'text', 20000 + 2 * ((7 * (r.origin_server_ts - 10000) / 3) % 600),
  CASE WHEN (r.origin_server_ts - 10000) / 3 % 4 = 0 THEN $2 ELSE $3 END::uuid, r.id, NULL, NULL, NULL
FROM message r WHERE r.scope_id = $1 AND r.origin_server_ts < 30000) f ON f.kind = k.name`,
		fixture+`SELECT 'redaction' AS kind, 40000 + r.origin_server_ts AS ts, $3::uuid AS sender, NULL::uuid AS root,
  a.id AS target, 'redaction' AS rel, NULL::uuid AS owner
FROM message r JOIN message a ON a.reply_root_id = r.id AND a.origin_server_ts BETWEEN 20000 AND 29999
WHERE r.scope_id = $1 AND r.reply_root_id IS NULL AND r.origin_server_ts < 30000 AND (r.origin_server_ts - 10000) / 3 % 50 = 0
UNION ALL SELECT 'text', 50000 + r.origin_server_ts, $3::uuid, r.id, NULL, NULL, $3::uuid
FROM message r WHERE r.scope_id = $1 AND r.reply_root_id IS NULL AND r.origin_server_ts < 30000
  AND (r.origin_server_ts - 10000) / 3 % 60 = 0) f ON f.kind = k.name`)
	var messages int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1`, threadRoom).Scan(&messages))
	require.GreaterOrEqual(t, messages, 2000)
	// The grouped statement the thread list read before, as the oracle of its answer.
	const groupedRoots = `SELECT root.id FROM message reply JOIN message root ON root.id = reply.reply_root_id AND root.scope_id = reply.scope_id
WHERE reply.scope_id = $1 AND reply.owner_actor_id IS NULL AND NOT message_redacted(reply.id)
  AND reply.payload IS DISTINCT FROM jsonb_build_object('refs', reply.payload->'refs')
GROUP BY root.id, root.sender_id
HAVING NOT $2 OR root.sender_id = $3 OR bool_or(reply.sender_id = $3)
ORDER BY max(reply.origin_server_ts) DESC`
	allRoots := oracle(groupedRoots, threadRoom, false, member)
	require.Len(t, allRoots, 600)
	threads := "/v1/rooms/" + url.PathEscape("!"+threadRoom.String()+":platform.test") + "/threads"

	events, next, _, sample := serve(threads + "?include=all&limit=50")
	require.Equal(t, allRoots[:50], events)
	require.NotEmpty(t, next)
	examined := convExaminedRows(t, pool, member, sample, "NativeSyncThreadRoots")
	t.Logf("thread list, first 50 of 600 roots (1,200 answers): message rows examined by scan %v", examined)
	// The walk stops at the page: its 51 newest answers, the 10 private rows above them and the one redacted newest
	// answer among them, never the other 1,138 answers or the 800 roots and main-timeline messages.
	require.Equal(t, float64(51+10+1), examined["idx_message_thread_reply"])
	require.LessOrEqual(t, convSum(examined), float64(4*(51+10+1)), "each walked answer costs its newest-answer probe and its root")
	events, _, _, _ = serve(threads + "?include=all&limit=50&from=" + url.QueryEscape(next))
	require.Equal(t, allRoots[50:100], events)

	events, next, _, _ = serve(threads + "?include=all&limit=1000")
	require.Len(t, events, 500, "a limit above the page maximum is served as 500 with the continuation token")
	require.NotEmpty(t, next)
	require.Equal(t, allRoots, drain(threads+"?include=all&limit=1000"), "paging by 500 reaches every root once, in order")
	mine := oracle(groupedRoots, threadRoom, true, member)
	require.NotEmpty(t, mine)
	require.Less(t, len(mine), 600)
	var participated []string
	for from := ""; ; {
		query := threads + "?include=participated&limit=50"
		if from != "" {
			query += "&from=" + url.QueryEscape(from)
		}
		page, more, _, _ := serve(query)
		participated = append(participated, page...)
		if more == "" {
			break
		}
		from = more
	}
	require.Equal(t, mine, participated)

	relationRoom := convRoom(t, pool, member, peer, false)
	// One event with 600 relations: thread answers, reactions on every 7th and edits on every 30th position, every 37th
	// relation redacted, and a reaction on every 11th answer one level down.
	insert(relationRoom,
		fixture+`SELECT 'text' AS kind, 1000 AS ts, $2::uuid AS sender, NULL::uuid AS root, NULL::uuid AS target,
  NULL::text AS rel, NULL::uuid AS owner) f ON f.kind = k.name`,
		fixture+`SELECT CASE WHEN g % 30 = 0 THEN 'replace' WHEN g % 7 = 0 THEN 'reaction' ELSE 'text' END AS kind,
  1000 + g AS ts, CASE WHEN g % 30 = 0 THEN $2 ELSE $3 END::uuid AS sender,
  CASE WHEN g % 30 <> 0 AND g % 7 <> 0 THEN e.id END AS root, CASE WHEN g % 30 = 0 OR g % 7 = 0 THEN e.id END AS target,
  CASE WHEN g % 30 = 0 THEN 'replace' WHEN g % 7 = 0 THEN 'reaction' END AS rel, NULL::uuid AS owner
FROM message e, generate_series(1, 600) g WHERE e.scope_id = $1) f ON f.kind = k.name`,
		fixture+`SELECT 'redaction' AS kind, 5000 + c.origin_server_ts AS ts, $3::uuid AS sender, NULL::uuid AS root,
  c.id AS target, 'redaction' AS rel, NULL::uuid AS owner FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts > 1000 AND c.origin_server_ts % 37 = 0
UNION ALL SELECT 'reaction', 9000 + c.origin_server_ts, $2::uuid, NULL, c.id, 'reaction', NULL
FROM message c WHERE c.scope_id = $1 AND c.reply_root_id IS NOT NULL AND c.origin_server_ts % 11 = 0) f ON f.kind = k.name`)
	var event uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM message WHERE scope_id=$1 AND origin_server_ts=1000`, relationRoom).Scan(&event))
	const directRelations = `SELECT m.id FROM message m
WHERE m.scope_id = $1 AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
  AND m.payload IS DISTINCT FROM jsonb_build_object('refs', m.payload->'refs')
  AND (m.reply_root_id = $2 AND 'thread' = ANY($3) OR m.relation_id = $2 AND m.relation_kind = ANY($3))
ORDER BY m.origin_server_ts DESC`
	every := oracle(directRelations, relationRoom, event, []string{"thread", "reaction", "replace"})
	answers := oracle(directRelations, relationRoom, event, []string{"thread"})
	require.Greater(t, len(every), 500)
	relations := "/v1/rooms/" + url.PathEscape("!"+relationRoom.String()+":platform.test") + "/relations/" + url.PathEscape(matrixclient.Event(event))

	events, next, _, sample = serve(relations + "?limit=50")
	require.Equal(t, every[:50], events)
	require.NotEmpty(t, next)
	examined = convExaminedRows(t, pool, member, sample, "NativeSyncEventRelations")
	t.Logf("relations, first 50 of %d (three kinds): message rows examined by scan %v", len(every), examined)
	require.LessOrEqual(t, convSum(examined), float64(3*51), "each kind reads at most its page from its own index")
	events, next, body, sample := serve(relations + "/m.thread?recurse=true&limit=50")
	require.Equal(t, answers[:50], events, "a thread answer has no thread of its own, so recursion adds none")
	require.NotEmpty(t, next)
	require.JSONEq(t, "3", string(body["recursion_depth"]))
	examined = convExaminedRows(t, pool, member, sample, "NativeSyncEventRelations")
	// The page's 51 answers and the two redacted ones among them (every 37th relation), from the root's index alone.
	require.Equal(t, float64(51+2), examined["idx_message_root"])
	require.Equal(t, float64(51+2), convSum(examined))

	events, next, _, _ = serve(relations + "?limit=1000")
	require.Len(t, events, 500)
	require.NotEmpty(t, next)
	require.Equal(t, every, drain(relations+"?limit=1000"), "paging by 500 reaches every relation once, newest first")
	forward := slices.Clone(every)
	slices.Reverse(forward)
	require.Equal(t, forward, drain(relations+"?dir=f&limit=1000"), "and oldest first")
}
