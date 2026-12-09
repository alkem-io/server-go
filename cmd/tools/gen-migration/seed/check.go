package seed

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// writeCheck renders the schema check of one golang-migrate table:
// the stated columns of the migrated table equal the file's rows, no row missing, none extra. The expectation table drops
// NOT NULL: a column the file does not state (credential's trigger-filled types) is not compared, so not required.
func writeCheck(c *bytes.Buffer, t string, names, values []string) {
	cols := strings.Join(names, ",")
	tmp := "seed_expect_" + t
	fmt.Fprintf(c, "CREATE TEMP TABLE %s (LIKE public.%s INCLUDING DEFAULTS);\n", tmp, quoteIdent(t))
	fmt.Fprintf(c, "DO $seed$ DECLARE a name; BEGIN FOR a IN SELECT attname FROM pg_attribute WHERE attrelid='%[1]s'::regclass AND attnum>0 AND attnotnull\n"+
		"  LOOP EXECUTE format('ALTER TABLE %[1]s ALTER COLUMN %%I DROP NOT NULL',a); END LOOP; END $seed$;\n", tmp)
	if len(values) > 0 {
		fmt.Fprintf(c, "INSERT INTO %s (%s) VALUES\n %s;\n", tmp, cols, strings.Join(values, ",\n "))
	}
	fmt.Fprintf(c, "DO $seed$ BEGIN\n  IF EXISTS (SELECT %[1]s FROM public.%[2]s EXCEPT ALL SELECT %[1]s FROM %[3]s)\n"+
		"    OR EXISTS (SELECT %[1]s FROM %[3]s EXCEPT ALL SELECT %[1]s FROM public.%[2]s) THEN\n"+
		"    RAISE EXCEPTION 'seed rows of %[4]s differ from %[5]s';\n  END IF;\n  RAISE NOTICE 'seed rows %[4]s ok';\nEND $seed$;\n",
		cols, quoteIdent(t), tmp, t, Dir)
}

// vocabCheck renders the label comparison of every vocabulary enum or domain with its vocab file.
func (r *renderer) vocabCheck(c *bytes.Buffer) error {
	paths, err := filepath.Glob(filepath.Join(r.root, Dir, "*", "vocab-*.tsv"))
	if err != nil {
		return err
	}
	slices.Sort(paths)
	for _, p := range paths {
		rel, err := filepath.Rel(filepath.Join(r.root, Dir), p)
		if err != nil {
			return err
		}
		f, err := r.read(rel)
		if err != nil {
			return err
		}
		labels := make([]string, 0, len(f.rows))
		for _, row := range f.rows {
			labels = append(labels, quote(row[0]))
		}
		typ := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "vocab-"), ".tsv")
		fmt.Fprintf(c, "DO $seed$ DECLARE got text[]; want text[]:=ARRAY[%s]::text[]; BEGIN\n"+
			"  SELECT CASE t.typtype WHEN 'e' THEN (SELECT array_agg(e.enumlabel::text ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid=t.oid)\n"+
			"    WHEN 'd' THEN (SELECT array_agg(m[1] ORDER BY m[1]) FROM pg_constraint k, regexp_matches(pg_get_constraintdef(k.oid),'''((?:[^'']|'''')*)''','g') m WHERE k.contypid=t.oid) END\n"+
			"    INTO got FROM pg_type t WHERE t.typname=%s AND t.typnamespace='public'::regnamespace;\n"+
			"  IF (SELECT typtype FROM pg_type WHERE typname=%[2]s AND typnamespace='public'::regnamespace)='d' THEN\n"+
			"    want:=ARRAY(SELECT x FROM unnest(want) x ORDER BY x);\n  END IF;\n"+
			"  IF got IS DISTINCT FROM want THEN RAISE EXCEPTION 'labels of %[3]s differ from %[4]s'; END IF;\n"+
			"  RAISE NOTICE 'seed vocabulary %[3]s ok';\nEND $seed$;\n", strings.Join(labels, ","), quote(typ), typ, rel)
	}
	return nil
}

// instanceCheck renders the assertion that every instance table present in the migration is empty.
func (r *renderer) instanceCheck(c *bytes.Buffer) error {
	b, err := r.read("application/boundary.tsv")
	if err != nil {
		return err
	}
	var tables []string
	for _, row := range b.rows {
		if row[1] == "instance" || row[1] == "bootstrap+instance" {
			tables = append(tables, quote(row[0]))
		}
	}
	fmt.Fprintf(c, "DO $seed$ DECLARE t text; n bigint; BEGIN\n  FOREACH t IN ARRAY ARRAY[%s]::text[] LOOP\n"+
		"    CONTINUE WHEN to_regclass(format('public.%%I',t)) IS NULL;\n"+
		"    EXECUTE format('SELECT count(*) FROM public.%%I',t) INTO n;\n"+
		"    IF n<>0 THEN RAISE EXCEPTION 'instance table %% holds %% rows after migration', t, n; END IF;\n"+
		"  END LOOP;\n  RAISE NOTICE 'seed instance tables empty ok';\nEND $seed$;\n", strings.Join(tables, ","))
	return nil
}
