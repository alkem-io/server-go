package classify

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Schema names written into the DISPOSABLE restore: the row-id classification tables, one per classified legacy
// table, and one `admitted` view per legacy table (its rows minus the orphaned ones) that the importers lower from.
const (
	ClassSchema    = "import_classification"
	AdmittedSchema = "admitted"
)

// IDs are the source row keys of one class, sorted: uuid-keyed tables fill UUIDs, integer-keyed tables Ints,
// composite-key tables Keys (column -> value; composite legacy keys are uuid columns).
type IDs struct {
	UUIDs []uuid.UUID
	Ints  []int64
	Keys  []map[string]uuid.UUID
}

func (i IDs) Len() int { return len(i.UUIDs) + len(i.Ints) + len(i.Keys) }

// TableResult partitions one classified table: Total = Valid() + Orphaned.Len() + BugHeritage.Len() + Refused.Len().
type TableResult struct {
	Total       int64
	Orphaned    IDs
	BugHeritage IDs
	Refused     IDs
	Exclusions  map[string]IDs
}

func (t TableResult) Valid() int64 {
	return t.Total - int64(t.Orphaned.Len()) - int64(t.BugHeritage.Len()) - int64(t.Refused.Len())
}

// Result is the classification. Census counts per table the rows each fired refused rule, and all of them ("union"),
// remove with their dependents; it is set only when census mode excluded rows.
type Result struct {
	Tables     map[string]TableResult
	Iterations int
	Census     map[string]map[string]int64
}

// Run classifies the legacy database behind tx (a fresh restore; refuses a second run): orphan rules to their
// least fixpoint through the admitted views, then the refused rules (a hit refuses the source unless census
// excludes it, see refuse), then the bug-heritage rules on the rows still admitted. A row keeps the first class
// and rule that matched it.
func Run(ctx context.Context, tx pgx.Tx, set RuleSet, census bool) (Result, error) {
	legacy, err := legacyTables(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	classified := map[string]bool{}
	for _, t := range set.Tables {
		if !legacy[t] {
			return Result{}, fmt.Errorf("rules declared for %s, which is no legacy table", t)
		}
		classified[t] = true
	}
	keys, err := install(ctx, tx, legacy, classified)
	if err != nil {
		return Result{}, err
	}
	res := Result{Tables: map[string]TableResult{}}
	for {
		res.Iterations++
		added, err := apply(ctx, tx, set.Rules, keys, Orphaned, Orphaned)
		if err != nil {
			return Result{}, err
		}
		if added == 0 {
			break
		}
	}
	if res.Census, err = refuse(ctx, tx, set.Rules, keys, census); err != nil {
		return Result{}, err
	}
	if _, err := apply(ctx, tx, set.Rules, keys, BugHeritage, BugHeritage); err != nil {
		return Result{}, err
	}
	for _, t := range set.Tables {
		r, err := readBack(ctx, tx, t, keys[t])
		if err != nil {
			return Result{}, err
		}
		res.Tables[t] = r
	}
	return res, nil
}

func legacyTables(ctx context.Context, tx pgx.Tx) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')`)
	if err != nil {
		return nil, fmt.Errorf("list legacy tables: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list legacy tables: %w", err)
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

// rowKey is how classification identifies a row of one legacy table: its primary key columns, or, for the PK-less
// legacy backup tables, an id that must still be unique and present.
type rowKey struct {
	columns []string
	types   []string
	fk      bool
}

func (k rowKey) list(alias string) string {
	cols := make([]string, len(k.columns))
	for i, c := range k.columns {
		cols[i] = alias + pgx.Identifier{c}.Sanitize()
	}
	return strings.Join(cols, ", ")
}

func (k rowKey) join(left, right string) string {
	conds := make([]string, len(k.columns))
	for i, c := range k.columns {
		q := pgx.Identifier{c}.Sanitize()
		conds[i] = left + "." + q + " = " + right + "." + q
	}
	return strings.Join(conds, " AND ")
}

func install(ctx context.Context, tx pgx.Tx, legacy, classified map[string]bool) (map[string]rowKey, error) {
	for _, s := range []string{ClassSchema, AdmittedSchema} {
		if _, err := tx.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{s}.Sanitize()); err != nil {
			return nil, fmt.Errorf("create schema %s (classification runs once per fresh restore): %w", s, err)
		}
	}
	names := make([]string, 0, len(legacy))
	for t := range legacy {
		names = append(names, t)
	}
	sort.Strings(names)
	keys := map[string]rowKey{}
	for _, t := range names {
		src := pgx.Identifier{"public", t}.Sanitize()
		def := "SELECT * FROM " + src
		if classified[t] {
			k, err := keyOf(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			keys[t] = k
			cls := pgx.Identifier{ClassSchema, t}.Sanitize()
			cols := make([]string, len(k.columns))
			for i, c := range k.columns {
				cols[i] = pgx.Identifier{c}.Sanitize() + " " + k.types[i] + " NOT NULL"
			}
			fk := ""
			if k.fk {
				fk = fmt.Sprintf(", FOREIGN KEY (%s) REFERENCES %s (%s)", k.list(""), src, k.list(""))
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (%s,
				class text NOT NULL CHECK (class IN ('%s', '%s', '%s')),
				rule text NOT NULL, PRIMARY KEY (%s)%s)`,
				cls, strings.Join(cols, ", "), Orphaned, BugHeritage, Refused, k.list(""), fk)); err != nil {
				return nil, fmt.Errorf("create classification table %s: %w", t, err)
			}
			def = fmt.Sprintf(`SELECT s.* FROM %s s WHERE NOT EXISTS
				(SELECT 1 FROM %s c WHERE %s AND c.class <> '%s')`, src, cls, k.join("c", "s"), BugHeritage)
		}
		if _, err := tx.Exec(ctx, "CREATE VIEW "+pgx.Identifier{AdmittedSchema, t}.Sanitize()+" AS "+def); err != nil {
			return nil, fmt.Errorf("create admitted view %s: %w", t, err)
		}
	}
	return keys, nil
}

func keyOf(ctx context.Context, tx pgx.Tx, table string) (rowKey, error) {
	src := pgx.Identifier{"public", table}.Sanitize()
	rows, err := tx.Query(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod)
		FROM pg_index i JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, n) ON true
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE i.indrelid = $1::regclass AND i.indisprimary ORDER BY a.attname`, src)
	var k rowKey
	if err == nil {
		err = scanKey(rows, &k)
	}
	if err != nil {
		return k, fmt.Errorf("row key of %s: %w", table, err)
	}
	if len(k.columns) == 0 {
		var idType string
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT format_type(atttypid, atttypmod) FROM pg_attribute
			WHERE attrelid = $1::regclass AND attname = 'id' AND NOT attisdropped), '')`, src).Scan(&idType); err != nil {
			return k, fmt.Errorf("row key of %s: %w", table, err)
		}
		var rowCount, distinct int64
		if err := tx.QueryRow(ctx, "SELECT count(*), count(DISTINCT id) FROM "+src).Scan(&rowCount, &distinct); err != nil {
			return k, fmt.Errorf("%s has neither a primary key nor an id column: %w", table, err)
		}
		if rowCount != distinct {
			return k, fmt.Errorf("%s has no primary key and %d of its %d ids are NULL or repeated", table, rowCount-distinct, rowCount)
		}
		k.columns, k.types = []string{"id"}, []string{idType}
	} else {
		k.fk = true
	}
	for i, typ := range k.types {
		single := len(k.columns) == 1 && (typ == "bigint" || typ == "integer")
		if typ != "uuid" && !single {
			return k, fmt.Errorf("%s: classification keys rows by uuid columns or a single integer id, %s is %q",
				table, k.columns[i], typ)
		}
	}
	return k, nil
}

func scanKey(rows pgx.Rows, k *rowKey) error {
	defer rows.Close()
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return err
		}
		k.columns, k.types = append(k.columns, name), append(k.types, typ)
	}
	return rows.Err()
}

// refuse applies each refused rule alone, with the dependents it would remove, and undoes it. A hit refuses the
// source before any write; census instead removes the hits of all refused rules and their dependents together.
func refuse(ctx context.Context, tx pgx.Tx, rules []Rule, keys map[string]rowKey, census bool) (map[string]map[string]int64, error) {
	counts, fired := map[string]map[string]int64{}, []string{}
	for _, r := range rules {
		if r.Class != Refused {
			continue
		}
		removed, err := exclude(ctx, tx, []Rule{r}, rules, keys, false)
		if err != nil {
			return nil, err
		}
		if len(removed) > 0 {
			counts[r.Name] = removed
			fired = append(fired, fmt.Sprintf("%s %v", r.Name, removed))
		}
	}
	if len(fired) == 0 {
		return nil, nil
	}
	if !census {
		return nil, fmt.Errorf("source refused before any write (census mode excludes instead): %s", strings.Join(fired, "; "))
	}
	removed, err := exclude(ctx, tx, rules, rules, keys, true)
	counts["union"] = removed
	return counts, err
}

// exclude marks the rows of the refused seed rules refused, closes them over the orphan rules (their dependents,
// also labelled refused) and counts refused rows per table; unless keep, it then undoes the marks.
func exclude(ctx context.Context, tx pgx.Tx, seeds, rules []Rule, keys map[string]rowKey, keep bool) (map[string]int64, error) {
	_, err := tx.Exec(ctx, "SAVEPOINT census")
	added := int64(0)
	if err == nil {
		added, err = apply(ctx, tx, seeds, keys, Refused, Refused)
	}
	for err == nil && added > 0 {
		added, err = apply(ctx, tx, rules, keys, Orphaned, Refused)
	}
	removed := map[string]int64{}
	for table := range keys {
		var n int64
		if err == nil {
			err = tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{ClassSchema, table}.Sanitize()+" WHERE class = $1", string(Refused)).Scan(&n)
		}
		if n > 0 {
			removed[table] = n
		}
	}
	if err == nil && !keep {
		_, err = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT census")
	}
	if err == nil {
		_, err = tx.Exec(ctx, "RELEASE SAVEPOINT census")
	}
	return removed, err
}

// apply inserts the rows of every rule of class `class`, labelled `as`.
func apply(ctx context.Context, tx pgx.Tx, rules []Rule, keys map[string]rowKey, class, as Class) (int64, error) {
	var added int64
	for _, r := range rules {
		if r.Class != class {
			continue
		}
		k := keys[r.Table]
		stmt := fmt.Sprintf(`INSERT INTO %s (%s, class, rule) SELECT %s, $1, $2 FROM (%s) q ON CONFLICT (%s) DO NOTHING`,
			pgx.Identifier{ClassSchema, r.Table}.Sanitize(), k.list(""), k.list("q."), r.SQL, k.list(""))
		tag, err := tx.Exec(ctx, stmt, string(as), r.Name)
		if err != nil {
			return 0, fmt.Errorf("rule %s (%s): %w", r.Name, r.Table, err)
		}
		added += tag.RowsAffected()
	}
	return added, nil
}

func readBack(ctx context.Context, tx pgx.Tx, table string, k rowKey) (TableResult, error) {
	r := TableResult{Exclusions: map[string]IDs{}}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{"public", table}.Sanitize()).Scan(&r.Total); err != nil {
		return r, fmt.Errorf("count %s: %w", table, err)
	}
	key := k.list("c.")
	if len(k.columns) > 1 {
		key = "to_jsonb(c) - ARRAY['class','rule']"
	}
	rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT c.class,c.rule,jsonb_agg(%s ORDER BY %s)
 FROM %s c GROUP BY GROUPING SETS ((c.class),(c.rule))
 HAVING GROUPING(c.rule)=1 OR bool_and(c.class<>'bug-heritage')`, key, k.list("c."), pgx.Identifier{ClassSchema, table}.Sanitize()))
	if err != nil {
		return r, fmt.Errorf("read classification %s: %w", table, err)
	}
	defer rows.Close()
	classes := map[Class]*IDs{Orphaned: &r.Orphaned, BugHeritage: &r.BugHeritage, Refused: &r.Refused}
	for rows.Next() {
		var class *Class
		var reason *string
		var value []byte
		if err := rows.Scan(&class, &reason, &value); err != nil {
			return r, err
		}
		var ids IDs
		switch {
		case len(k.columns) > 1:
			err = json.Unmarshal(value, &ids.Keys)
		case k.types[0] == "uuid":
			err = json.Unmarshal(value, &ids.UUIDs)
		default:
			err = json.Unmarshal(value, &ids.Ints)
		}
		if err != nil {
			return r, err
		}
		if reason != nil {
			r.Exclusions[*reason] = ids
		} else {
			*classes[*class] = ids
		}
	}
	return r, rows.Err()
}
