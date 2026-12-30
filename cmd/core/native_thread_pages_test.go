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
	"github.com/alkem-io/server-go/internal/app"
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

// convPages serves Matrix list pages to the member and reads the fixture and the oracles of the page tests.
type convPages struct {
	t            *testing.T
	pool         *pgxpool.Pool
	router       http.Handler
	read         func(path string) *http.Request
	member, peer uuid.UUID
}

func (p convPages) serve(path string) (events []string, next string, body map[string]json.RawMessage, sample convRequestSample) {
	p.t.Helper()
	r := p.read(path)
	w := httptest.NewRecorder()
	p.router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), convRequestSampleKey{}, &sample)))
	require.Equal(p.t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
	require.NoError(p.t, json.Unmarshal(w.Body.Bytes(), &body))
	var chunk []struct {
		ID string `json:"event_id"`
	}
	require.NoError(p.t, json.Unmarshal(body["chunk"], &chunk))
	for _, event := range chunk {
		events = append(events, event.ID)
	}
	if raw, ok := body["next_batch"]; ok {
		next = convJSONString(p.t, raw)
	}
	return events, next, body, sample
}

// drain pages the list to its end and checks that every page before the last is full.
func (p convPages) drain(path string, size int) []string {
	p.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	all := []string{}
	for query := path; ; {
		events, next, _, _ := p.serve(query)
		all = append(all, events...)
		if next == "" {
			return all
		}
		require.Len(p.t, events, size, "a page before the last is full")
		query = path + sep + "from=" + url.QueryEscape(next)
	}
}

func (p convPages) oracle(sql string, args ...any) []string {
	p.t.Helper()
	rows, err := p.pool.Query(p.t.Context(), sql, args...)
	require.NoError(p.t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(p.t, err)
	events := make([]string, len(ids))
	for i, id := range ids {
		events[i] = matrixclient.Event(id)
	}
	return events
}

// insert runs the fixture statements with the room, the member and the peer as their parameters.
func (p convPages) insert(room uuid.UUID, statements ...string) {
	p.t.Helper()
	ctx := p.t.Context()
	require.NoError(p.t, pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		for _, statement := range statements {
			if _, err := tx.Exec(ctx, statement, room, p.member, p.peer); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err := p.pool.Exec(ctx, `ANALYZE message`) // the planner sees the fixture, as autovacuum shows it a live table
	require.NoError(p.t, err)
}

// convPageFixture inserts the rows its SELECT lists (kind, ts, sender, root, target, rel, owner) into room $1; a reaction
// or edit names the root of its chain as the message writer does.
const convPageFixture = `WITH k AS (SELECT name, id, $1::uuid AS room, $2::uuid AS member, $3::uuid AS peer
  FROM attribute_type WHERE namespace = 'native' AND kind = 'message')
INSERT INTO message(scope_id, origin_server_ts, kind_id, sender_id, reply_root_id, relation_id, relation_kind, owner_actor_id,
  relation_root_id, payload)
SELECT $1, f.ts, k.id, f.sender, f.root, f.target, f.rel, f.owner,
       (SELECT COALESCE(t.relation_root_id, t.reply_root_id, t.id) FROM message t WHERE t.id = f.target AND f.rel IN ('reaction', 'replace')),
       jsonb_build_object('body', 'page fixture', 'key', '👍', 'refs', jsonb_build_object('actors', jsonb_build_array(f.sender), 'subjects', '[]'::jsonb))
FROM k JOIN (`

// convRelationTree is the recursive read the chain root's recursive page replaced ($1 room, $2 event), the oracle of every
// recursive page: it walks three levels from the event, each node a valid thread answer, reaction or edit of this room,
// and stops below a redacted, private or scrubbed one.
const convRelationTree = `WITH RECURSIVE tree(id, ts, rel, depth) AS (
  SELECT $2::uuid, 0::bigint, ''::text, 0
  UNION ALL
  SELECT c.id, c.origin_server_ts, c.rel, tree.depth + 1 FROM tree CROSS JOIN LATERAL (
    SELECT m.id, m.origin_server_ts, 'thread'::text AS rel, m.scope_id, m.owner_actor_id, m.payload FROM message m WHERE m.reply_root_id = tree.id
    UNION ALL
    SELECT m.id, m.origin_server_ts, m.relation_kind, m.scope_id, m.owner_actor_id, m.payload FROM message m
    WHERE m.relation_id = tree.id AND m.relation_kind IN ('reaction', 'replace')) c
  WHERE tree.depth < 3 AND c.scope_id = $1 AND c.owner_actor_id IS NULL AND NOT message_redacted(c.id)
    AND c.payload IS DISTINCT FROM jsonb_build_object('refs', c.payload->'refs'))`

// convRelationWalk lists the walk's events of the kinds $3, newest first.
const convRelationWalk = convRelationTree + `
SELECT id FROM tree WHERE depth > 0 AND rel = ANY($3) ORDER BY ts DESC`

// testMatrixThreadAndRelationPages proves that the thread list and an event's relations read their page, not the room
// or the event's whole relation set, and serve every row once across pages, as the statements they replace did.
func testMatrixThreadAndRelationPages(t *testing.T, pool *pgxpool.Pool, router http.Handler, member, peer uuid.UUID,
	read func(path string) *http.Request,
) {
	t.Helper()
	ctx := t.Context()
	p := convPages{t: t, pool: pool, router: router, read: read, member: member, peer: peer}
	serve, drain, oracle, insert, fixture := p.serve, p.drain, p.oracle, p.insert, convPageFixture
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
	require.Equal(t, allRoots, drain(threads+"?include=all&limit=1000", 500), "paging by 500 reaches every root once, in order")
	mine := oracle(groupedRoots, threadRoom, true, member)
	require.NotEmpty(t, mine)
	require.Less(t, len(mine), 600)
	var participated []string
	for from := ""; ; {
		query := threads + "?include=participated&limit=50"
		if from != "" {
			query += "&from=" + url.QueryEscape(from)
		}
		page, more, _, pageSample := serve(query)
		if from == "" {
			sample = pageSample
		}
		participated = append(participated, page...)
		if more == "" {
			break
		}
		from = more
	}
	require.Equal(t, mine, participated)
	var own, ownAnywhere int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE scope_id = $1 AND state_key IS NULL
  AND (relation_kind IS NULL OR relation_kind = 'reply')), count(*) FROM message WHERE sender_id = $2`, threadRoom, member).Scan(&own, &ownAnywhere))
	examined = convExaminedRows(t, pool, member, sample, "NativeSyncParticipatedThreadRoots")
	t.Logf("participated thread list, first 50 of %d roots, reader wrote %d messages here, %d in all rooms: message rows examined by scan %v",
		len(mine), own, ownAnywhere, examined)
	// The read starts from the reader's own roots and answers (in this small database PostgreSQL may take them from
	// the reader's messages in every room), never the room's other messages, and costs each of those threads its root
	// and one row of its newest-answer seek.
	require.Equal(t, float64(len(mine)), examined["idx_message_root"])
	require.LessOrEqual(t, convSum(examined), float64(ownAnywhere+2*len(mine)))

	testMatrixRelationPages(p)
}

// testMatrixRelationPages proves that an event's relations, one level or recursive, read their page and give the
// answers of the reads they replaced, in both directions and for every relation type.
func testMatrixRelationPages(p convPages) {
	t, pool, member, peer, ctx := p.t, p.pool, p.member, p.peer, p.t.Context()
	serve, drain, oracle, insert, fixture := p.serve, p.drain, p.oracle, p.insert, convPageFixture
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
FROM message c WHERE c.scope_id = $1 AND c.reply_root_id IS NOT NULL AND c.origin_server_ts % 11 = 0) f ON f.kind = k.name`,
		// Below the first level: an edit of every 13th answer, a reaction on each of the event's reactions and a private
		// reaction on every 17th answer; then a reaction on the edits, on the reactions on reactions and on the answers'
		// reactions (the third level), every other edit and every other reaction on a reaction redacted; then a fourth
		// and a fifth level, and every third reaction of the third level redacted.
		fixture+`SELECT 'replace' AS kind, 20000 + r.origin_server_ts AS ts, $3::uuid AS sender, NULL::uuid AS root, r.id AS target,
  'replace' AS rel, NULL::uuid AS owner FROM message r
WHERE r.scope_id = $1 AND r.reply_root_id IS NOT NULL AND r.origin_server_ts < 2000 AND r.origin_server_ts % 13 = 0
UNION ALL SELECT 'reaction', 60000 + c.origin_server_ts, $2::uuid, NULL, c.id, 'reaction', NULL
FROM message c WHERE c.scope_id = $1 AND c.relation_kind = 'reaction' AND c.origin_server_ts < 2000
UNION ALL SELECT 'reaction', 700000 + r.origin_server_ts, $3::uuid, NULL, r.id, 'reaction', $3::uuid
FROM message r WHERE r.scope_id = $1 AND r.reply_root_id IS NOT NULL AND r.origin_server_ts < 2000 AND r.origin_server_ts % 17 = 0) f ON f.kind = k.name`,
		fixture+`SELECT 'reaction' AS kind, 100000 + c.origin_server_ts AS ts, $2::uuid AS sender, NULL::uuid AS root, c.id AS target,
  'reaction' AS rel, NULL::uuid AS owner FROM message c WHERE c.scope_id = $1 AND (c.origin_server_ts BETWEEN 10001 AND 10600
  OR c.origin_server_ts BETWEEN 21001 AND 21600 OR c.origin_server_ts BETWEEN 61001 AND 61600)
UNION ALL SELECT 'redaction', 400000 + c.origin_server_ts, $3::uuid, NULL, c.id, 'redaction', NULL
FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts % 2 = 0
  AND (c.origin_server_ts BETWEEN 21001 AND 21600 OR c.origin_server_ts BETWEEN 61001 AND 61600)) f ON f.kind = k.name`,
		fixture+`SELECT 'reaction' AS kind, 200000 + c.origin_server_ts AS ts, $3::uuid AS sender, NULL::uuid AS root, c.id AS target,
  'reaction' AS rel, NULL::uuid AS owner FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts BETWEEN 110001 AND 161600
UNION ALL SELECT 'redaction', 400000 + c.origin_server_ts, $3::uuid, NULL, c.id, 'redaction', NULL
FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts BETWEEN 110001 AND 110600 AND c.origin_server_ts % 3 = 0) f ON f.kind = k.name`,
		fixture+`SELECT 'reaction' AS kind, 300000 + c.origin_server_ts AS ts, $2::uuid AS sender, NULL::uuid AS root, c.id AS target,
  'reaction' AS rel, NULL::uuid AS owner FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts BETWEEN 310001 AND 361600
  AND c.origin_server_ts % 5 = 0) f ON f.kind = k.name`,
		// A redacted root with reactions, answers and edits, and a reaction on each of those.
		fixture+`SELECT 'text' AS kind, 3000 AS ts, $2::uuid AS sender, NULL::uuid AS root, NULL::uuid AS target,
  NULL::text AS rel, NULL::uuid AS owner) f ON f.kind = k.name`,
		fixture+`SELECT CASE WHEN g <= 10 THEN 'reaction' WHEN g <= 20 THEN 'text' ELSE 'replace' END AS kind, 3000 + g AS ts,
  $2::uuid AS sender, CASE WHEN g BETWEEN 11 AND 20 THEN e.id END AS root, CASE WHEN g <= 10 OR g > 20 THEN e.id END AS target,
  CASE WHEN g <= 10 THEN 'reaction' WHEN g > 20 THEN 'replace' END AS rel, NULL::uuid AS owner
FROM message e, generate_series(1, 25) g WHERE e.scope_id = $1 AND e.origin_server_ts = 3000) f ON f.kind = k.name`,
		fixture+`SELECT 'redaction' AS kind, 3100 AS ts, $3::uuid AS sender, NULL::uuid AS root, e.id AS target, 'redaction' AS rel,
  NULL::uuid AS owner FROM message e WHERE e.scope_id = $1 AND e.origin_server_ts = 3000
UNION ALL SELECT 'reaction', 200 + c.origin_server_ts, $3::uuid, NULL, c.id, 'reaction', NULL
FROM message c WHERE c.scope_id = $1 AND c.origin_server_ts BETWEEN 3001 AND 3025) f ON f.kind = k.name`,
		// A redaction strips its target and the target's edits down to their refs, as the redaction trigger does. The rows
		// below a redacted target stay, as before this change or where a reaction committed beside the redaction.
		`UPDATE message t SET payload = jsonb_build_object('refs', t.payload->'refs')
FROM message r WHERE r.scope_id = $1 AND r.relation_kind = 'redaction' AND t.sender_id IN ($2, $3)
  AND (t.id = r.relation_id OR t.relation_kind = 'replace' AND t.relation_id = r.relation_id)`)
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

	events, next, _, sample := serve(relations + "?limit=50")
	require.Equal(t, every[:50], events)
	require.NotEmpty(t, next)
	examined := convExaminedRows(t, pool, member, sample, "NativeSyncEventRelations")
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
	require.Equal(t, every, drain(relations+"?limit=1000", 500), "paging by 500 reaches every relation once, newest first")
	forward := slices.Clone(every)
	slices.Reverse(forward)
	require.Equal(t, forward, drain(relations+"?dir=f&limit=1000", 500), "and oldest first")

	walk := convRelationWalk
	// The reactions and edits a kind's seek passes on the way to its 51st answer: the page and the rows it skips (below
	// the third level, redacted or private ones, or rows below a redacted one), never an older one.
	const window = convRelationTree + `, answer AS (
  SELECT ts, rel, row_number() OVER (PARTITION BY rel ORDER BY ts DESC) AS n FROM tree WHERE depth > 0 AND rel IN ('reaction', 'replace'))
SELECT count(*) FROM message m WHERE m.relation_root_id = $2 AND m.relation_kind IN ('reaction', 'replace')
  AND m.origin_server_ts >= COALESCE((SELECT a.ts FROM answer a WHERE a.rel = m.relation_kind AND a.n = 51), 0)`
	var redactedRoot, answer uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT id FROM message WHERE scope_id=$1 AND origin_server_ts=3000),
  (SELECT id FROM message WHERE scope_id=$1 AND origin_server_ts=1001)`, relationRoom).Scan(&redactedRoot, &answer))
	all := []string{"thread", "reaction", "replace"}
	recursive := oracle(walk, relationRoom, event, all)
	var below int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND origin_server_ts > 1600 AND origin_server_ts <> 3000
  AND (origin_server_ts < 3000 OR origin_server_ts > 3225)`, relationRoom).Scan(&below))
	t.Logf("recursive relations of the event: %d of %d stored rows below its first level", len(recursive)-len(every), below)
	require.Greater(t, len(recursive), len(every)+150, "the levels below the first add reactions and edits")
	events, next, body, sample = serve(relations + "?recurse=true&limit=50")
	require.Equal(t, recursive[:50], events)
	require.NotEmpty(t, next)
	require.JSONEq(t, "3", string(body["recursion_depth"]))
	examined = convExaminedRows(t, pool, member, sample, "NativeSyncEventRelationChain")
	var passed int
	require.NoError(t, pool.QueryRow(ctx, window, relationRoom, event).Scan(&passed))
	t.Logf("recursive relations, first 50 of %d (three kinds, three levels), %d reactions and edits up to each kind's page end: "+
		"message rows examined by scan %v", len(recursive), passed, examined)
	require.Equal(t, float64(51+2), examined["idx_message_root"], "the answers' seek, as on the first level")
	// EXPLAIN reports the rows a filter removed as a rounded average over the kinds' seeks, hence the delta of one.
	require.InDelta(t, float64(passed), examined["idx_message_relation_root"], 1, "the reactions and edits up to each kind's page end")
	require.LessOrEqual(t, examined["message_pkey"], float64(2*passed), "each at most the two levels above it")
	require.InDelta(t, float64(51+2+passed), convSum(examined)-examined["message_pkey"], 1)
	paths := map[string][]string{"": all, "/m.annotation": {"reaction"}, "/m.replace": {"replace"}, "/m.thread": {"thread"}}
	for root, base := range map[uuid.UUID]string{event: relations, redactedRoot: strings.TrimSuffix(relations, url.PathEscape(matrixclient.Event(event))) +
		url.PathEscape(matrixclient.Event(redactedRoot))} {
		for path, kinds := range paths {
			want := oracle(walk, relationRoom, root, kinds)
			require.Equal(t, want, drain(base+path+"?recurse=true&limit=50", 50), "%s%s newest first", base, path)
			slices.Reverse(want)
			require.Equal(t, want, drain(base+path+"?recurse=true&dir=f&limit=50", 50), "%s%s oldest first", base, path)
		}
	}
	// An event inside a chain walks its own few levels.
	inside := strings.TrimSuffix(relations, url.PathEscape(matrixclient.Event(event))) + url.PathEscape(matrixclient.Event(answer))
	events, _, _, sample = serve(inside + "?recurse=true&limit=50")
	require.Equal(t, oracle(walk, relationRoom, answer, all), events)
	examined = convExaminedRows(t, pool, member, sample, "NativeSyncEventRelationTree")
	t.Logf("recursive relations of an answer with an edit and reactions: %d events, message rows examined by scan %v", len(events), examined)
}

// testMatrixRedactionRemovesRelationsBelow proves that redacting a reply, reaction or edit removes what hangs below it
// in the redaction's transaction, keeps the stub and its redaction, leaves a redacted root's relations as they were,
// that the root's recursive page then equals the walk it replaced, and that a retry of a removed event's transaction
// ID is a new request.
func testMatrixRedactionRemovesRelationsBelow(t *testing.T, pool *pgxpool.Pool, router http.Handler, member, peer uuid.UUID,
	memberCookie, peerCookie *http.Cookie, request convMatrixRequest, read func(path string) *http.Request,
) {
	t.Helper()
	ctx := t.Context()
	room := convRoom(t, pool, member, peer, false)
	base := "/v3/rooms/" + url.PathEscape("!"+room.String()+":platform.test")
	pages := convPages{t: t, pool: pool, router: router, member: member, peer: peer, read: read}
	var txn int
	id := func(response map[string]json.RawMessage) uuid.UUID {
		parsed, err := matrixclient.ParseEvent(convJSONString(t, response["event_id"]))
		require.NoError(t, err)
		return parsed
	}
	sent := map[uuid.UUID][2]string{} // each write's path and body, to retry it
	put := func(cookie *http.Cookie, path, body string) uuid.UUID {
		t.Helper()
		written := id(request(t, http.MethodPut, path, body, cookie, http.StatusOK))
		sent[written] = [2]string{path, body}
		return written
	}
	send := func(cookie *http.Cookie, kind, content string, args ...any) uuid.UUID {
		t.Helper()
		txn++
		for i, arg := range args {
			if event, ok := arg.(uuid.UUID); ok {
				args[i] = matrixclient.Event(event)
			}
		}
		return put(cookie, fmt.Sprintf("%s/send/%s/t%d", base, kind, txn), fmt.Sprintf(content, args...))
	}
	const text, answer = `{"msgtype":"m.text","body":%q}`, `{"msgtype":"m.text","body":"answer","m.relates_to":{"rel_type":"m.thread","event_id":%q}}`
	const react = `{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":%q}}`
	const edit = `{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`
	redact := func(cookie *http.Cookie, target uuid.UUID) uuid.UUID {
		t.Helper()
		txn++
		return put(cookie, fmt.Sprintf("%s/redact/%s/t%d", base, url.PathEscape(matrixclient.Event(target)), txn), "{}")
	}
	stored := func(ids ...uuid.UUID) []uuid.UUID {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT id FROM message WHERE id = ANY($1)`, ids)
		require.NoError(t, err)
		kept, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		return kept
	}
	walked := func(root uuid.UUID) {
		t.Helper()
		relations := "/v1/rooms/" + url.PathEscape("!"+room.String()+":platform.test") + "/relations/" + url.PathEscape(matrixclient.Event(root))
		want := pages.oracle(convRelationWalk, room, root, []string{"thread", "reaction", "replace"})
		require.Equal(t, want, pages.drain(relations+"?recurse=true&limit=2", 2))
		slices.Reverse(want)
		require.Equal(t, want, pages.drain(relations+"?recurse=true&dir=f&limit=2", 2))
	}

	root := send(memberCookie, "m.room.message", text, "root")
	reply := send(peerCookie, "m.room.message", answer, root)
	onReply := send(peerCookie, "m.reaction", react, reply, "👍")
	undone := send(memberCookie, "m.reaction", react, reply, "🎉")
	undo := redact(memberCookie, undone)
	replyEdit := send(peerCookie, "m.room.message", edit, reply)
	onEdit := send(memberCookie, "m.reaction", react, replyEdit, "👀")
	onReaction := send(memberCookie, "m.reaction", react, onReply, "➕")
	onRoot := send(peerCookie, "m.reaction", react, root, "👍")
	request(t, http.MethodPost, base+"/receipt/m.read/"+url.PathEscape(matrixclient.Event(onReaction)), "{}", memberCookie, http.StatusOK)
	send(peerCookie, "m.room.message", text, "unread after the receipt")
	walked(root)
	below := []uuid.UUID{onReply, undone, undo, replyEdit, onEdit, onReaction}
	require.Len(t, stored(below...), len(below))
	roomID := "!" + room.String() + ":platform.test"
	unread := func() (classic, sliding app.ConversationUnread) {
		t.Helper()
		var full struct {
			Rooms struct {
				Join map[string]struct {
					Unread    app.ConversationUnread `json:"unread_notifications"`
					Ephemeral json.RawMessage        `json:"ephemeral"`
				}
			}
		}
		response := request(t, http.MethodGet, "/v3/sync?filter="+url.QueryEscape(`{"room":{"timeline":{"limit":0}}}`), "", memberCookie, http.StatusOK)
		require.NoError(t, json.Unmarshal(response["rooms"], &full.Rooms))
		require.Contains(t, string(full.Rooms.Join[roomID].Ephemeral), matrixclient.Event(onReaction), "the member's receipt is served")
		var list struct {
			Rooms map[string]app.ConversationUnread
		}
		response = request(t, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
			fmt.Sprintf(`{"room_subscriptions":{%q:{"timeline_limit":0}}}`, roomID), memberCookie, http.StatusOK)
		require.NoError(t, json.Unmarshal(response["rooms"], &list.Rooms))
		return full.Rooms.Join[roomID].Unread, list.Rooms[roomID]
	}
	classic, sliding := unread()
	require.Positive(t, classic.Notifications)
	require.Equal(t, classic, sliding)

	// The redacted reply takes its edit, the reactions on it, on its edit and on its reaction, and the earlier redaction
	// of one of them; the reply, its redaction and the root's own reaction stay.
	replyRedaction := redact(peerCookie, reply)
	require.Empty(t, stored(below...))
	require.ElementsMatch(t, []uuid.UUID{root, reply, replyRedaction, onRoot}, stored(root, reply, replyRedaction, onRoot))
	walked(root)
	// The member's receipt keeps its position: it names the removed reaction, as a receipt names any event it was given,
	// and both syncs serve it with the same unread counts as before.
	var target uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT target_id FROM read_marker WHERE room_id=$1 AND reader_id=$2 AND kind='receipt'`,
		room, member).Scan(&target))
	require.Equal(t, onReaction, target)
	afterClassic, afterSliding := unread()
	require.Equal(t, classic, afterClassic)
	require.Equal(t, sliding, afterSliding)

	// The removed rows took their retry identity with them. A retry of the reaction or the edit on the redacted reply, or
	// of the redaction of a reaction on it, is answered as the same write under a new transaction ID is, and writes nothing.
	count := func() (n int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id = $1`, room).Scan(&n))
		return n
	}
	rows := count()
	forbidden := map[string]json.RawMessage{"errcode": json.RawMessage(`"M_FORBIDDEN"`), "error": json.RawMessage(`"forbidden"`)}
	for event, cookie := range map[uuid.UUID]*http.Cookie{onReply: peerCookie, replyEdit: peerCookie, undo: memberCookie} {
		retry := sent[event]
		require.Equal(t, forbidden, request(t, http.MethodPut, retry[0], retry[1], cookie, http.StatusForbidden))
		require.Equal(t, forbidden, request(t, http.MethodPut, retry[0]+"-new", retry[1], cookie, http.StatusForbidden))
	}
	require.Equal(t, rows, count())
	// The same transaction ID sent to another live target is a new send: a new event on that target, which its own retry
	// returns, and nothing removed comes back.
	moved := fmt.Sprintf(react, matrixclient.Event(root), "🎈")
	again := id(request(t, http.MethodPut, sent[onReply][0], moved, peerCookie, http.StatusOK))
	require.Equal(t, again, id(request(t, http.MethodPut, sent[onReply][0], moved, peerCookie, http.StatusOK)))
	require.NotContains(t, below, again)
	var on uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT relation_id FROM message WHERE id = $1`, again).Scan(&on))
	require.Equal(t, root, on)
	require.Empty(t, stored(below...))
	require.Equal(t, rows+1, count())

	// A redacted reaction takes the reactions on it; a redacted edit takes the reactions on the edit, not the original's.
	reaction := send(memberCookie, "m.reaction", react, root, "❤️")
	onIt := send(peerCookie, "m.reaction", react, reaction, "➕")
	second := send(memberCookie, "m.room.message", answer, root)
	secondEdit := send(memberCookie, "m.room.message", edit, second)
	onSecondEdit := send(peerCookie, "m.reaction", react, secondEdit, "👀")
	onSecond := send(peerCookie, "m.reaction", react, second, "👍")
	reactionRedaction, editRedaction := redact(memberCookie, reaction), redact(memberCookie, secondEdit)
	require.Empty(t, stored(onIt, onSecondEdit))
	require.ElementsMatch(t, []uuid.UUID{reaction, reactionRedaction, second, secondEdit, onSecond, editRedaction},
		stored(reaction, reactionRedaction, second, secondEdit, onSecond, editRedaction))
	walked(root)

	// A redacted root keeps its answers and reactions, readable as before.
	other := send(memberCookie, "m.room.message", text, "other root")
	otherAnswer := send(peerCookie, "m.room.message", answer, other)
	onOther := send(peerCookie, "m.reaction", react, other, "👍")
	onOtherAnswer := send(memberCookie, "m.reaction", react, otherAnswer, "👍")
	otherRedaction := redact(memberCookie, other)
	require.Len(t, stored(other, otherAnswer, onOther, onOtherAnswer, otherRedaction), 5)
	walked(other)
}
