package classify_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/classify"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Legacy-shaped fixture: a_grand -> b_child -> root (owner chain), c_outbox (bigint key) -> b_child, d_backup
// without a primary key. File order runs the dependant before its owner, so closure needs several iterations.
const fixtureDDL = `
CREATE TABLE root (id uuid PRIMARY KEY);
CREATE TABLE b_child (id uuid PRIMARY KEY, "rootId" uuid, name text NOT NULL);
CREATE TABLE a_grand (id uuid PRIMARY KEY, "childId" uuid);
CREATE TABLE c_outbox (id bigint PRIMARY KEY, "childId" uuid);
CREATE TABLE d_backup (id uuid);
CREATE TABLE e_member (conversation uuid, actor uuid, PRIMARY KEY (conversation, actor));`

var fixtureRules = fstest.MapFS{
	"rules/a_grand.sql": {Data: []byte(`-- rule: a-grand-no-child
-- class: orphaned
-- why: a grandchild exists only under its child
-- cite: test
SELECT g.id FROM a_grand g WHERE NOT EXISTS (SELECT 1 FROM admitted.b_child c WHERE c.id = g."childId")
`)},
	"rules/b_child.sql": {Data: []byte(`-- rule: b-child-no-root
-- class: orphaned
-- why: a child exists only under its root
-- cite: test
SELECT c.id FROM b_child c WHERE NOT EXISTS (SELECT 1 FROM admitted.root r WHERE r.id = c."rootId");
-- rule: b-child-comma
-- class: bug-heritage
-- why: names with a comma are refused
-- cite: test
SELECT id FROM b_child WHERE name LIKE '%,%'
`)},
	"rules/c_outbox.sql": {Data: []byte(`-- rule: c-outbox-no-child
-- class: orphaned
-- why: an outbox row needs its child
-- cite: test
SELECT o.id FROM c_outbox o WHERE NOT EXISTS (SELECT 1 FROM admitted.b_child c WHERE c.id = o."childId")
`)},
	"rules/d_backup.sql": {Data: []byte(`-- valid: nothing refuses a backup row
-- cite: test
`)},
	"rules/e_member.sql": {Data: []byte(`-- rule: e-member-no-child
-- class: orphaned
-- why: a membership needs its child
-- cite: test
SELECT m.conversation, m.actor FROM e_member m WHERE NOT EXISTS (SELECT 1 FROM admitted.b_child c WHERE c.id = m.conversation)
`)},
}

func legacy(t *testing.T, ddl string) (*pgxpool.Pool, context.Context) {
	t.Helper()
	pool := testkit.EmptyDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, ddl)
	require.NoError(t, err)
	return pool, ctx
}

func run(t *testing.T, ctx context.Context, pool *pgxpool.Pool, set classify.RuleSet) (classify.Result, error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	res, err := classify.Run(ctx, tx, set, false)
	if err != nil {
		require.NoError(t, tx.Rollback(ctx))
		return res, err
	}
	require.NoError(t, tx.Commit(ctx))
	return res, nil
}

func TestRunClosesOrphansThroughAdmittedOwners(t *testing.T) {
	pool, ctx := legacy(t, fixtureDDL)
	r1, c1, c2, c3 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	g1, g2, g3, b1 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	missing := uuid.New()
	for _, insert := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO root VALUES ($1)`, []any{r1}},
		{`INSERT INTO b_child VALUES ($1, $2, 'ok'), ($3, $4, 'bad,'), ($5, $2, 'bad,')`, []any{c1, r1, c2, missing, c3}},
		{`INSERT INTO a_grand VALUES ($1, $2), ($3, $4), ($5, $6)`, []any{g1, c1, g2, c2, g3, missing}},
		{`INSERT INTO c_outbox VALUES (1, $1), (2, $2)`, []any{c2, c1}},
		{`INSERT INTO d_backup VALUES ($1)`, []any{b1}},
		{`INSERT INTO e_member VALUES ($1, $2), ($3, $2)`, []any{c2, r1, c1}},
	} {
		_, err := pool.Exec(ctx, insert.sql, insert.args...)
		require.NoError(t, err)
	}
	set, err := classify.Parse(fixtureRules, "rules")
	require.NoError(t, err)

	res, err := run(t, ctx, pool, set)
	require.NoError(t, err)

	require.Equal(t, 3, res.Iterations, "g2 is orphaned only after its child c2: a second pass, then a quiet one")
	child := res.Tables["b_child"]
	require.Equal(t, []uuid.UUID{c2}, child.Orphaned.UUIDs, "orphaned wins over the comma rule")
	require.Equal(t, []uuid.UUID{c3}, child.BugHeritage.UUIDs)
	require.Equal(t, int64(1), child.Valid())
	require.ElementsMatch(t, []uuid.UUID{g2, g3}, res.Tables["a_grand"].Orphaned.UUIDs)
	require.Equal(t, []int64{1}, res.Tables["c_outbox"].Orphaned.Ints)
	require.Equal(t, int64(1), res.Tables["d_backup"].Valid())
	require.Equal(t, []map[string]uuid.UUID{{"actor": r1, "conversation": c2}}, res.Tables["e_member"].Orphaned.Keys,
		"composite keys classify by every key column")
	require.NotContains(t, res.Tables, "root", "a table without a rules file is not classified")

	var rule string
	require.NoError(t, pool.QueryRow(ctx, `SELECT rule FROM import_classification.b_child WHERE id = $1`, c2).Scan(&rule))
	require.Equal(t, "b-child-no-root", rule)
	admitted, err := pool.Query(ctx, `SELECT id FROM admitted.b_child`)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(admitted, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{c1, c3}, ids, "bug heritage stays admitted; only orphans leave the population")
	var roots int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM admitted.root`).Scan(&roots))
	require.Equal(t, 1, roots)

	_, err = run(t, ctx, pool, set)
	require.ErrorContains(t, err, "classification runs once per fresh restore")
}

func TestRunRefusesRowsItCannotIdentify(t *testing.T) {
	set, err := classify.Parse(fixtureRules, "rules")
	require.NoError(t, err)

	pool, ctx := legacy(t, fixtureDDL)
	id := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO d_backup VALUES ($1), ($1)`, id)
	require.NoError(t, err)
	_, err = run(t, ctx, pool, set)
	require.ErrorContains(t, err, "d_backup has no primary key and 1 of its 2 ids are NULL or repeated")

	pool, ctx = legacy(t, `CREATE TABLE root (id uuid PRIMARY KEY);`)
	_, err = run(t, ctx, pool, set)
	require.ErrorContains(t, err, "rules declared for a_grand, which is no legacy table")

	pool, ctx = legacy(t, fixtureDDL+`DROP TABLE c_outbox; CREATE TABLE c_outbox (id text PRIMARY KEY, "childId" uuid);`)
	_, err = run(t, ctx, pool, set)
	require.ErrorContains(t, err, `c_outbox: classification keys rows by uuid columns or a single integer id, id is "text"`)
}

func TestParseRefusesUndeclaredRules(t *testing.T) {
	rule := func(header string) fstest.MapFS {
		return fstest.MapFS{"r/t.sql": {Data: []byte(header + "\nSELECT id FROM t\n")}}
	}
	for name, tc := range map[string]struct {
		fs   fstest.MapFS
		want string
	}{
		"uncited":       {rule("-- rule: t-x\n-- class: orphaned"), "no -- cite:"},
		"unknown class": {rule("-- rule: t-x\n-- class: odd\n-- cite: c"), `class "odd" is not`},
		"valid and rule": {rule("-- valid: none\n-- rule: t-x\n-- class: orphaned\n-- cite: c"),
			"either -- valid: (no refusing rule) or at least one rule"},
		"empty":         {fstest.MapFS{"r/t.sql": {Data: []byte("-- nothing\n")}}, "either -- valid:"},
		"valid uncited": {fstest.MapFS{"r/t.sql": {Data: []byte("-- valid: all rows\n")}}, "-- valid: needs a -- cite:"},
		"stray SQL":     {fstest.MapFS{"r/t.sql": {Data: []byte("SELECT 1\n")}}, "SQL outside a rule"},
		"no statement":  {fstest.MapFS{"r/t.sql": {Data: []byte("-- rule: t-x\n-- class: orphaned\n-- cite: c\n")}}, "no SELECT"},
		"no rule files": {fstest.MapFS{"r/README": {Data: []byte("x")}}, "no rules files under r"},
		"twice": {fstest.MapFS{
			"r/t.sql": {Data: []byte("-- rule: x\n-- class: orphaned\n-- cite: c\nSELECT id FROM t\n")},
			"r/u.sql": {Data: []byte("-- rule: x\n-- class: orphaned\n-- cite: c\nSELECT id FROM u\n")},
		}, "rule x declared twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := classify.Parse(tc.fs, "r")
			require.ErrorContains(t, err, tc.want)
		})
	}
}
