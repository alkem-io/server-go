package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

const activityFacts = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`

// The space and membership feeds, counted and page-only, read their scope keys through the covering index;
// this package's plan guard audits the statement on every path, the cursor and several time windows included.
func TestActivityPageReadsScopeKeys(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "activity-plan", "activity-plan@example.test")
	var space, sub uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'activity-plan','Activity plan',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'activity-plan-sub','Activity plan sub',$2,NULL,$3)`,
		space, activityFacts, user.UserID).Scan(&sub))
	var deep, platform uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'activity-plan-deep','Activity plan deep',$2,NULL,$3),platform_id()`,
		sub, activityFacts, user.UserID).Scan(&deep, &platform))
	activityBackground(t, pool, user)
	// 3 rows in the space and 2 in its subspace, 40 days apart, and 1 hidden.
	_, err := pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1::uuid,x.s,x.s,$2::uuid,x.n<6,now()-(x.n-1)*interval '40 days'
 FROM unnest(ARRAY[$2::uuid,$3::uuid,$2::uuid,$3::uuid,$2::uuid,$3::uuid]) WITH ORDINALITY x(s,n)`, user.UserID, space, sub)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `VACUUM ANALYZE activity, entity`)
	require.NoError(t, err)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	actor := app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	// The space walk ends from the self-parented platform and from a deep space.
	bounded, cancel := context.WithTimeout(actor, 10*time.Second)
	defer cancel()
	for _, root := range []uuid.UUID{platform, deep} {
		rows, _, n, err := store.ActivityPage(bounded, app.ActivityQuery{Space: &root, First: 3, Total: true})
		require.NoError(t, err)
		require.Empty(t, rows)
		require.Zero(t, n)
	}
	for _, scope := range []*uuid.UUID{&space, nil} {
		for _, total := range []bool{true, false} {
			first, more, n, err := store.ActivityPage(actor, app.ActivityQuery{Space: scope, First: 3, Total: total})
			require.NoError(t, err)
			require.Len(t, first, 3)
			require.True(t, more)
			rest, more, _, err := store.ActivityPage(actor, app.ActivityQuery{Space: scope, First: 3, Total: total,
				AfterCreated: &first[2].CreatedAt, AfterRow: &first[2].RowID})
			require.NoError(t, err)
			require.Len(t, rest, 2)
			require.False(t, more, "five visible rows: the second page is the last")
			require.True(t, rest[0].CreatedAt.Before(first[2].CreatedAt))
			if total {
				require.Equal(t, 5, n)
			}
		}
	}
	// A dense month, one readable space with 100,000 recent rows, and a sparse history, a space with 100 subspaces of
	// one row each 13 to 36 months back: each page reads about its own size from the activity indexes and probes them
	// once per window, never once per scope.
	var dense, history uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'activity-plan-dense','Activity plan dense',$1,$2,$3),
 create_space_graph(platform_id(),'activity-plan-history','Activity plan history',$1,$2,$3)`, activityFacts, user.AccountID, user.UserID).Scan(&dense, &history))
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1,$2,$2,$2,true,now()-g*interval '1 second' FROM generate_series(1,100000) g
 UNION ALL SELECT 'seen',$1,s,s,$3,true,date_trunc('month',now())-interval '13 months'-n*interval '1 week'
 FROM generate_series(1,100) n CROSS JOIN LATERAL create_space_graph($3,'activity-plan-history-'||n,'History sub',$4,NULL,$1) s`,
		user.UserID, dense, history, activityFacts)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `VACUUM ANALYZE activity, entity`)
	require.NoError(t, err)
	tx := activityViewerTx(t, pool, user.UserID, "auto")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// The dense page reads about its own size; the history page reads only its own 100 keys and the page rows. A
	// primitive scan of an array key counts as a scan, so the scans are the probes. The primary key, the one index led
	// by time, gives at most the page rows.
	for scope, most := range map[*uuid.UUID]int64{&dense: 4 * 20, &history: 100 + 2*20} {
		params := sqlc.ReadActivityPageParams{Space: scope, PageLimit: 20}
		for range 2 {
			var rows []sqlc.ReadActivityPageRow
			read, keys, probes := activitySteps(t, tx, func() {
				rows, err = sqlc.New(tx).ReadActivityPage(ctx, params)
				require.NoError(t, err)
				require.Len(t, rows, 20)
			})
			t.Logf("page of 20: %d index entries, %d probes", keys, probes)
			require.LessOrEqual(t, keys, most, "index entries read for one page")
			require.LessOrEqual(t, read["activity_pkey"][0], int64(20), "the time-led primary key gives at most the page rows")
			require.LessOrEqual(t, probes, int64(2*20+13), "probes for one page: the page rows and each window once")
			params.AfterCreated, params.AfterRow = rows[19].CreatedAt, rows[19].RowID
		}
	}
}

// A feed over several spaces reads its window and its page rows in the month index (#448). On a space with 20
// subspaces whose newest rows share this UTC month, the first page and the cursor page each search idx_activity_month
// once for the window and once for the page rows and never probe the scope index, and they return the rows the same
// feed reads without the month index. A broken gate for a feed of several scopes, or a plan back on the scope index,
// fails here.
func TestActivityFeedOverSpacesReadsTheMonthIndex(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "activity-month", "activity-month@example.test")
	activityBackground(t, pool, user)
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'activity-month','Activity month',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	// 10 rows for each of the 21 scopes, interleaved, all after this UTC month's start and before now
	_, err := pool.Exec(ctx, `WITH s AS MATERIALIZED (SELECT $2::uuid AS id UNION ALL
 SELECT create_space_graph($2,'activity-month-'||n,'Activity month sub',$3,NULL,$1) FROM generate_series(1,20) n),
 k AS (SELECT array_agg(s.id) AS ids FROM s),
 m AS (SELECT LEAST(interval '1 second',(now()-(date_trunc('month',now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'))/300) AS step)
 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1,k.ids[1+g%21],k.ids[1+g%21],$2,true,now()-g*m.step FROM k,m,generate_series(1,210) g`,
		user.UserID, space, activityFacts)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `VACUUM ANALYZE activity, entity`)
	require.NoError(t, err)
	for _, plan := range []string{"force_generic_plan", "force_custom_plan"} {
		t.Run(plan, func(t *testing.T) { activityMonthPages(t, pool, user.UserID, space, plan) })
	}
}

// activityMonthPages reads the feed's first and cursor page under plan, then again without the month index.
func activityMonthPages(t *testing.T, pool *pgxpool.Pool, viewer, space uuid.UUID, plan string) {
	ctx := t.Context()
	tx := activityViewerTx(t, pool, viewer, plan)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	pages := func() [][]int64 {
		params := sqlc.ReadActivityPageParams{Space: &space, PageLimit: 20}
		keys := make([][]int64, 0, 2)
		for range 2 {
			rows, err := sqlc.New(tx).ReadActivityPage(ctx, params)
			require.NoError(t, err)
			require.Len(t, rows, 20)
			page := make([]int64, len(rows))
			scopes := map[uuid.UUID]bool{}
			for i, row := range rows {
				page[i] = *row.RowID
				scopes[*row.ScopeID] = true
			}
			require.Greater(t, len(scopes), 1, "the page holds rows of several scopes")
			keys = append(keys, page)
			params.AfterCreated, params.AfterRow = rows[19].CreatedAt, rows[19].RowID
		}
		return keys
	}
	var read [][]int64
	steps, _, _ := activitySteps(t, tx, func() { read = pages() })
	t.Logf("month index %v, scope index %v", steps["idx_activity_month"], steps["idx_activity_scope_time"])
	require.Equal(t, int64(4), steps["idx_activity_month"][1], "each page searches the month index once for its window and once for its rows")
	require.Zero(t, steps["idx_activity_scope_time"][1], "a feed over several spaces probes no scope key")
	// the same pages without the month index are the scope-key read's
	_, err := tx.Exec(ctx, `SAVEPOINT scope_keys; DROP INDEX idx_activity_month`)
	require.NoError(t, err)
	require.Equal(t, pages(), read, "the month index returns the scope-key read's rows")
	_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT scope_keys`)
	require.NoError(t, err)
}

// activityL is the matrix's page size, above the count of months a page of the small months spans.
const activityL = 25

// activityShapes are the matrix's data shapes: the viewer's rows in a space S, its subspace and another space R ($2, $3,
// $4; {L} is the page size), and whether the cursor lies past the newest group of ties instead of at the first page's last
// row. Small months hold 6 rows each. Ties before the cursor are older than it, so the cursor page
// reads into them; ties after it are newer, behind it.
var activityShapes = []struct {
	name, rows string
	past       bool
}{
	{"dense month", `SELECT $2::uuid,now()-g*interval '50 ms' FROM generate_series(1,50000) g
 UNION ALL SELECT $3::uuid,now()-g*interval '500 ms'-interval '1 ms' FROM generate_series(1,5000) g
 UNION ALL SELECT $4::uuid,now()-g*interval '500 ms'-interval '2 ms' FROM generate_series(1,5000) g`, false},
	{"small months", `SELECT x.s,date_trunc('month',now())-m*interval '1 month'+interval '3 days'+x.o*interval '1 hour'
 FROM generate_series(15,27) m CROSS JOIN unnest(ARRAY[$2::uuid,$2::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid]) WITH ORDINALITY x(s,o)`, false},
	{"ties before the cursor", `SELECT $2::uuid,now()-g*interval '1 minute' FROM generate_series(1,{L}) g
 UNION ALL SELECT s,now()-interval '1 hour' FROM unnest(ARRAY[$2::uuid,$3::uuid,$4::uuid]) s CROSS JOIN generate_series(1,2*{L})
 UNION ALL ` + activityOlder, false},
	{"ties at the cursor", `SELECT $2::uuid,now()-g*interval '1 minute' FROM generate_series(1,{L}/2) g
 UNION ALL SELECT s,now()-interval '1 hour' FROM unnest(ARRAY[$2::uuid,$3::uuid,$4::uuid]) s CROSS JOIN generate_series(1,2*{L})
 UNION ALL ` + activityOlder, false},
	{"ties after the cursor", `SELECT s,now()-interval '1 minute' FROM unnest(ARRAY[$2::uuid,$3::uuid,$4::uuid]) s CROSS JOIN generate_series(1,2*{L})
 UNION ALL ` + activityOlder, true},
}

const activityOlder = `SELECT x.s,now()-interval '1 day'-g*interval '1 minute'-x.o*interval '1 second'
 FROM unnest(ARRAY[$2::uuid,$3::uuid,$4::uuid]) WITH ORDINALITY x(s,o) CROSS JOIN generate_series(1,2*{L}) g`

// activityRead is one read of a cell: the activity index entries and buffers it read, its probes (index scans), the
// sequential scans of activity, the primary key's entries, and the invariant's bound on its entries.
type activityRead struct{ keys, buffers, probes, seq, pkey, bound int64 }

// The invariant over the whole matrix: {first page, cursor page} x {space
// feed, membership feed} x {total off, on} x the five shapes, each read under the generic and the custom plan, before
// and after unrelated scopes' rows grow on the shape's own timestamps and in every month, and after the space's own rows
// grow newer than the cursor. Every read stays within its bound (2·S·L+2·L entries page-only, the counted keys and the
// page counted), never scans activity sequentially and takes at most the page rows from the primary key. Growth outside
// a cell's answer leaves its entries flat. Unrelated scopes' entries can come to lie between the cell's scope keys in
// the one scope index, so an array probe may part into one probe per scope key, never more; each probe then stays within
// the ungrown read's buffers per probe and one more tree level and one more leaf, as the index grows deeper. The space's
// newer rows are the first page's answer and the exact total's, so they are held flat on the page-only cursor pages only.
func TestActivityPageInvariantMatrix(t *testing.T) {
	t.Parallel()
	t.Log("matrix\tshape\tpage\tfeed\ttotal\tplan\tkeys\tbuffers\tprobes\tkeys_unrelated\tbuffers_unrelated\tprobes_unrelated\tkeys_newer\tbuffers_newer\tprobes_newer\tbound\tverdict")
	for _, shape := range activityShapes {
		// Each shape builds its own database, so the five run side by side.
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			var failed []string
			reads := activityShapeReads(t, shape.rows, shape.past)
			for c := range 16 {
				f, p, w, k := c>>3, c>>2&1, c>>1&1, c&1
				r := [3]activityRead{reads[0][f][p][w][k], reads[1][f][p][w][k], reads[2][f][p][w][k]}
				verdict := activityVerdict(r, p, w, int64(2+f))
				line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s", shape.name, []string{"first", "cursor"}[p],
					[]string{"space", "membership"}[f], []string{"off", "on"}[w], []string{"generic", "custom"}[k],
					r[0].keys, r[0].buffers, r[0].probes, r[1].keys, r[1].buffers, r[1].probes, r[2].keys, r[2].buffers, r[2].probes, r[0].bound, verdict)
				t.Log("matrix\t" + line)
				if verdict[0] == 'N' {
					failed = append(failed, line)
				}
			}
			require.Empty(t, failed)
		})
	}
}

// activityVerdict holds one cell to the invariant over its three reads (before growth, after unrelated rows, after the
// space's newer rows) for page p (1: after the cursor), total w (1: selected) and the feed's scope keys.
func activityVerdict(r [3]activityRead, p, w int, scopes int64) string {
	for _, x := range r {
		if x.keys > x.bound || x.seq > 0 || x.pkey > activityL {
			return "NOT within bound"
		}
	}
	flat := func(b activityRead) bool {
		return b.keys <= r[0].keys && b.probes <= scopes*r[0].probes && b.buffers*r[0].probes <= b.probes*(r[0].buffers+2*r[0].probes)
	}
	switch {
	case !flat(r[1]):
		return "NOT flat under unrelated rows"
	case w == 1:
		return "flat; the total counts the newer rows"
	case p == 0:
		return "flat; the newer rows are the first page"
	case !flat(r[2]):
		return "NOT flat under newer rows"
	}
	return "flat"
}

// activityShapeReads builds one shape over the background in its own database and reads every cell before growth, after
// unrelated scopes' rows join the shape's newest 100 timestamps (1,000 each) and every month (2,000 each), and after
// 10,000 rows of the space join the newest timestamp and as many the later cursor's, newer by row than both cursors,
// which stay fixed.
func activityShapeReads(t *testing.T, rows string, past bool) (out [3][2][2][2][2]activityRead) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "activity-matrix", "activity-matrix@example.test")
	activityBackground(t, pool, user)
	var space, sub, other uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH s AS (SELECT create_space_graph(platform_id(),'activity-matrix','Activity matrix',$1,$2,$3) AS id)
 SELECT s.id,create_space_graph(s.id,'activity-matrix-sub','Activity matrix sub',$1,NULL,$3),
  create_space_graph(platform_id(),'activity-matrix-other','Activity matrix other',$1,$2,$3) FROM s`,
		activityFacts, user.AccountID, user.UserID).Scan(&space, &sub, &other))
	_, err := pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1::uuid,r.s,r.s,CASE WHEN r.s=$4::uuid THEN $4::uuid ELSE $2::uuid END,true,r.c
 FROM (`+strings.ReplaceAll(rows, "{L}", strconv.Itoa(activityL))+`) r(s,c)`, user.UserID, space, sub, other)
	require.NoError(t, err)
	activityVacuum(t, pool)
	var cursors [2]sqlc.ReadActivityPageRow
	var newest time.Time
	for f, scope := range []*uuid.UUID{&space, nil} {
		tx := activityViewerTx(t, pool, user.UserID, "auto")
		feed, err := sqlc.New(tx).ReadActivityPage(ctx, sqlc.ReadActivityPageParams{Space: scope, PageLimit: 8 * activityL})
		require.NoError(t, err)
		require.NoError(t, tx.Rollback(ctx))
		cursors[f] = feed[activityL-1]
		for i := 0; past && feed[i].CreatedAt.Equal(*feed[0].CreatedAt); i++ {
			cursors[f] = feed[i+1]
		}
		newest = *feed[0].CreatedAt
	}
	reader, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close(context.WithoutCancel(ctx))) }()
	out[0] = activityMatrixStage(t, reader, user.UserID, &space, cursors)
	_, err = pool.Exec(ctx, `WITH g AS MATERIALIZED (SELECT array_agg(create_space_graph(platform_id(),NULL,'Unrelated',$2::jsonb,$3::uuid,$1::uuid,
  p_creator_roles=>false)) AS ids FROM generate_series(1,20)),
 ts AS MATERIALIZED (SELECT DISTINCT created_at FROM activity WHERE scope_id=ANY($4::uuid[]) ORDER BY created_at DESC LIMIT 100)
 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',g.ids[1+n*7%20],g.ids[1+n%20],g.ids[1+n%20],g.ids[1+n%20],true,ts.created_at FROM g CROSS JOIN ts CROSS JOIN generate_series(1,1000) n
 UNION ALL SELECT 'seen',g.ids[1+n*7%20],g.ids[1+n%20],g.ids[1+n%20],g.ids[1+n%20],true,date_trunc('month',now())-m*interval '1 month'+n*interval '10 minutes'
 FROM g CROSS JOIN generate_series(0,27) m CROSS JOIN generate_series(1,2000) n`,
		user.UserID, activityFacts, user.AccountID, []uuid.UUID{space, sub, other})
	require.NoError(t, err)
	activityVacuum(t, pool)
	out[1] = activityMatrixStage(t, reader, user.UserID, &space, cursors)
	later := *cursors[0].CreatedAt
	if cursors[1].CreatedAt.After(later) {
		later = *cursors[1].CreatedAt
	}
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1::uuid,$2::uuid,$2::uuid,$2::uuid,true,c FROM unnest($3::timestamptz[]) c CROSS JOIN generate_series(1,10000)`,
		user.UserID, space, []time.Time{newest, later})
	require.NoError(t, err)
	activityVacuum(t, pool)
	out[2] = activityMatrixStage(t, reader, user.UserID, &space, cursors)
	return out
}

// activityMatrixStage reads the 16 cells of one shape at one stage: feed f, page p, total w and plan k.
func activityMatrixStage(t *testing.T, reader *pgx.Conn, viewer uuid.UUID, space *uuid.UUID,
	cursors [2]sqlc.ReadActivityPageRow) (out [2][2][2][2]activityRead) {
	t.Helper()
	for c := range 16 {
		f, p, w, k := c>>3, c>>2&1, c>>1&1, c&1
		params := sqlc.ReadActivityPageParams{Space: []*uuid.UUID{space, nil}[f], PageLimit: activityL, WithTotal: w == 1}
		if p == 1 {
			params.AfterCreated, params.AfterRow = cursors[f].CreatedAt, cursors[f].RowID
		}
		out[f][p][w][k] = activityCellRead(t, reader, viewer, []string{"force_generic_plan", "force_custom_plan"}[k], params, int64(2+f))
	}
	return out
}

// activityCellRead warms the connection, measures a second read, and checks ordering past the cursor. The first read
// in the transaction plans the statement and loads activity's caches, so the second one's counters hold its own reads.
func activityCellRead(t *testing.T, reader *pgx.Conn, viewer uuid.UUID, plan string,
	params sqlc.ReadActivityPageParams, scopes int64) activityRead {
	t.Helper()
	ctx := t.Context()
	tx := activityViewerTx(t, reader, viewer, plan)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err := sqlc.New(tx).ReadActivityPage(ctx, params)
	require.NoError(t, err)
	var rows []sqlc.ReadActivityPageRow
	steps, keys, probes := activitySteps(t, tx, func() {
		rows, err = sqlc.New(tx).ReadActivityPage(ctx, params)
		require.NoError(t, err)
		require.Len(t, rows, activityL)
	})
	if params.AfterCreated != nil {
		at, row := *rows[0].CreatedAt, *rows[0].RowID
		require.True(t, at.Before(*params.AfterCreated) || at.Equal(*params.AfterCreated) && row < *params.AfterRow, "the page starts after its cursor")
	}
	r := activityRead{keys: keys, probes: probes, seq: steps["heap"][1], pkey: steps["activity_pkey"][0],
		bound: 2*scopes*activityL + 2*activityL}
	for _, step := range steps {
		r.buffers += step[2]
	}
	if params.WithTotal {
		r.bound = rows[0].Total + activityL
	}
	return r
}

// activityViewerTx opens a transaction acting as viewer under plan_cache_mode plan; the caller rolls it back.
func activityViewerTx(t *testing.T, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, viewer uuid.UUID, plan string) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true),set_config('plan_cache_mode',$2,true)`,
		viewer.String(), plan)
	require.NoError(t, err)
	return tx
}

// The matrix reads each stage on the heap vacuum leaves. A snapshot older than the stage's rows, held while the stage
// vacuums as a concurrent autovacuum ANALYZE holds one, must not leave those rows' pages to be fetched by the reads.
func TestActivityVacuumWaitsOutAnOlderSnapshot(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "activity-vacuum", "activity-vacuum@example.test")
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'activity-vacuum','Activity vacuum',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	older, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = older.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`)
	require.NoError(t, err)
	_, err = older.Exec(ctx, `SELECT FROM activity LIMIT 1`)
	require.NoError(t, err)
	vacuums := `SELECT pg_stat_get_vacuum_count('activity'::regclass)`
	var before int64
	require.NoError(t, pool.QueryRow(ctx, vacuums).Scan(&before))
	// The snapshot is released only once the stage's first vacuum of activity has run under it (VACUUM counts itself
	// before it returns), so that vacuum cannot mark the new pages and the helper has to vacuum again.
	released := make(chan struct{})
	go func() {
		defer close(released)
		defer func() { _ = older.Rollback(context.WithoutCancel(ctx)) }()
		deadline := time.After(30 * time.Second)
		for {
			// every way out but the counted vacuum fails the test: a released snapshot must never let it pass unproven
			var n int64
			if err := pool.QueryRow(ctx, vacuums).Scan(&n); err != nil {
				t.Errorf("reading activity's vacuum count: %v", err)
				return
			}
			if n > before {
				return
			}
			select {
			case <-deadline:
				t.Errorf("no vacuum of activity ran under the older snapshot")
				return
			case <-ctx.Done():
				t.Errorf("the test ended before a vacuum of activity ran under the older snapshot")
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { <-released })
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',$1::uuid,$2::uuid,$2::uuid,$2::uuid,true,now()-g*interval '1 second' FROM generate_series(1,5000) g`, user.UserID, space)
	require.NoError(t, err)
	activityVacuum(t, pool)
	var visible, pages int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT relallvisible,relpages FROM pg_class WHERE oid='activity'::regclass`).Scan(&visible, &pages))
	require.Equal(t, pages, visible, "every activity page is all-visible after the stage's vacuum")
}

// activityVacuum vacuums and analyzes until every activity page is all-visible, so each stage is read on the heap vacuum
// leaves. A snapshot older than the stage's rows (a concurrent autovacuum ANALYZE in this database, say) keeps VACUUM
// from marking their pages, and the reads would then count heap visits that measure vacuum timing, not the read.
func activityVacuum(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for {
		_, err := pool.Exec(t.Context(), `VACUUM ANALYZE activity, entity`)
		require.NoError(t, err)
		var visible bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT relallvisible=relpages FROM pg_class WHERE oid='activity'::regclass`).Scan(&visible))
		if visible {
			return
		}
		select {
		case <-t.Context().Done():
			require.NoError(t, t.Context().Err(), "activity's pages never all became visible")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// activityBackground adds unrelated activity: 20,000 rows over 400 days in 150 other spaces and a subspace of each, by
// as many actors, so the scope keys are selective as on real data and each month holds about 1,500 rows; and an early
// month holding one unrelated space's rows only, as a platform's first months do, which no read bounded by time reads.
func activityBackground(t *testing.T, pool *pgxpool.Pool, user userAccount) {
	t.Helper()
	ctx := t.Context()
	_, err := pool.Exec(ctx, `WITH l0 AS MATERIALIZED (
 SELECT create_space_graph(platform_id(),NULL,'Unrelated',$2::jsonb,$3::uuid,$1::uuid,p_creator_roles=>false) AS id
 FROM generate_series(1,150)
), other AS MATERIALIZED (SELECT array_agg(o.id) AS ids FROM (SELECT id FROM l0 UNION ALL
 SELECT create_space_graph(l0.id,NULL,'Unrelated sub',$2::jsonb,NULL,$1::uuid,p_creator_roles=>false) FROM l0) o)
 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT 'seen',o.ids[1+g*7%300],o.ids[1+g%300],o.ids[1+g%300],o.ids[1+g%300],true,now()-g*interval '29 minutes'
 FROM other o CROSS JOIN generate_series(1,20000) g
 UNION ALL SELECT 'seen',s,s,s,s,true,date_trunc('month',now())-interval '14 months'+g*interval '1 hour'
 FROM create_space_graph(platform_id(),NULL,'Early',$2::jsonb,$3::uuid,$1::uuid,p_creator_roles=>false) s CROSS JOIN generate_series(1,300) g`,
		user.UserID, activityFacts, user.AccountID)
	require.NoError(t, err)
}

// activitySteps runs read in tx and returns what it read per activity index (by name) and for activity's heap ("heap"):
// entries returned (heap: rows a sequential scan read), scans started (heap: sequential scans) and buffers fetched (heap:
// its pages and visibility map); and the entries and scans of all activity indexes together.
func activitySteps(t *testing.T, tx pgx.Tx, read func()) (steps map[string][3]int64, keys, probes int64) {
	t.Helper()
	count := func() map[string][3]int64 {
		rows, err := tx.Query(t.Context(), `SELECT s.n,sum(pg_stat_get_xact_tuples_returned(s.o))::bigint,
 sum(pg_stat_get_xact_numscans(s.o))::bigint,sum(pg_stat_get_xact_blocks_fetched(s.o))::bigint
 FROM (SELECT 'heap' AS n,'activity'::regclass::oid AS o
 UNION ALL SELECT i.indexrelid::regclass::text,i.indexrelid FROM pg_index i WHERE i.indrelid='activity'::regclass) s GROUP BY s.n`)
		require.NoError(t, err)
		out := map[string][3]int64{}
		for rows.Next() {
			var n string
			var v [3]int64
			require.NoError(t, rows.Scan(&n, &v[0], &v[1], &v[2]))
			out[n] = v
		}
		require.NoError(t, rows.Err())
		return out
	}
	before := count()
	read()
	steps = count()
	for n, v := range steps {
		steps[n] = [3]int64{v[0] - before[n][0], v[1] - before[n][1], v[2] - before[n][2]}
		if n != "heap" {
			keys, probes = keys+steps[n][0], probes+steps[n][1]
		}
	}
	return steps, keys, probes
}

func TestCardTextTreatsAnAttachmentBodyAsACaptionOnlyBesideItsFilename(t *testing.T) {
	t.Parallel()
	text := func(s string) *string { return &s }
	for _, tc := range []struct {
		name                      string
		has                       bool
		body, mediaType, filename string
		want                      *string
	}{
		{"text message", true, "hello", "", "", text("hello")},
		{"empty text message", true, "", "", "", text("")},
		{"no message", false, "", "", "", nil},
		{"captionless image, body is the file name", true, "cat.png", "image", "", nil},
		{"captionless image, body equals the stored filename", true, "cat.png", "image", "cat.png", nil},
		{"captionless image, empty body", true, "", "image", "cat.png", nil},
		{"captioned file", true, "the minutes", "file", "minutes.pdf", text("the minutes")},
	} {
		require.Equal(t, tc.want, cardText(tc.has, tc.body, tc.mediaType, tc.filename), tc.name)
	}
}
