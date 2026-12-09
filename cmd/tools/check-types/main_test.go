package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunClassifiesSessionScratchTables(t *testing.T) {
	for _, tc := range []struct {
		name string
		ddl  string
		exit int
	}{
		{"temporary", "CREATE TEMP TABLE scratch (id uuid);", 0},
		{"temporary long spelling", "CREATE TEMPORARY TABLE IF NOT EXISTS scratch (id uuid);", 0},
		{"temporary schema", "CREATE TABLE pg_temp.scratch (id uuid);", 0},
		{"unquoted uppercase temporary schema", "CREATE TABLE PG_TEMP.scratch (id uuid);", 0},
		{"unquoted mixed-case temporary schema", "CREATE TABLE pg_TEMP.scratch (id uuid);", 0},
		{"quoted uppercase persistent schema", "CREATE SCHEMA \"PG_TEMP\";\nCREATE TABLE \"PG_TEMP\".events (id uuid);", 1},
		{"quoted mixed-case persistent schema", `CREATE TABLE "Pg_Temp".events (id uuid);`, 1},
		{"quoted temporary schema", `CREATE TABLE IF NOT EXISTS "pg_temp"."scratch" (id uuid);`, 0},
		{"persistent", "CREATE TABLE events (id uuid);", 1},
		{"unlogged persistent", "CREATE UNLOGGED TABLE audit.events (id uuid);", 1},
		{"similar persistent name", "CREATE TABLE pg_temp_events (id uuid);", 1},
		{"both", "CREATE TEMP TABLE events (id uuid);\nCREATE TABLE events (id uuid);", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typeRunFixture(t)
			if err := os.WriteFile(ddlFile, []byte(tc.ddl), 0o600); err != nil {
				t.Fatal(err)
			}
			writeCounts(t)
			var stdout, stderr bytes.Buffer
			if got := run(false, &stdout, &stderr); got != tc.exit {
				t.Fatalf("exit=%d want=%d stderr=%q", got, tc.exit, stderr.String())
			}
		})
	}
}

func TestRunRejectsGrowthAndWritesUpdatedBaseline(t *testing.T) {
	t.Run("graphql cap", func(t *testing.T) {
		dir := typeRunFixture(t)
		var definitions strings.Builder
		for n := 0; n < 11; n++ {
			fmt.Fprintf(&definitions, "type Added%d { id: ID! }\n", n)
		}
		if err := os.WriteFile(filepath.Join(dir, "graphql", "types.graphql"), []byte(definitions.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCounts(t)
		if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 1 {
			t.Fatalf("graphql cap exit=%d", got)
		}
	})

	t.Run("domain package", func(t *testing.T) {
		dir := typeRunFixture(t)
		if err := os.Mkdir(filepath.Join(dir, "domain", "new"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeCounts(t)
		if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 1 {
			t.Fatalf("domain package exit=%d", got)
		}
	})

	t.Run("update", func(t *testing.T) {
		typeRunFixture(t)
		if got := run(true, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
			t.Fatalf("update exit=%d", got)
		}
		if _, err := os.Stat(baselineFile); err != nil {
			t.Fatalf("updated baseline: %v", err)
		}
	})

	t.Run("invalid baseline", func(t *testing.T) {
		typeRunFixture(t)
		if err := os.WriteFile(baselineFile, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 2 {
			t.Fatalf("invalid baseline exit=%d", got)
		}
	})

	t.Run("clean", func(t *testing.T) {
		typeRunFixture(t)
		writeCounts(t)
		if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
			t.Fatalf("clean exit=%d", got)
		}
	})

	t.Run("missing baseline is empty baseline", func(t *testing.T) {
		typeRunFixture(t)
		if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
			t.Fatalf("missing baseline exit=%d", got)
		}
	})

	t.Run("update write error", func(t *testing.T) {
		dir := typeRunFixture(t)
		baselineFile = filepath.Join(dir, "baseline-directory")
		if err := os.Mkdir(baselineFile, 0o700); err != nil {
			t.Fatal(err)
		}
		if got := run(true, &bytes.Buffer{}, &bytes.Buffer{}); got != 2 {
			t.Fatalf("update write exit=%d", got)
		}
	})
}

func TestRunReportsCollectionError(t *testing.T) {
	typeRunFixture(t)
	if err := os.Remove(ddlFile); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run(false, &bytes.Buffer{}, &stderr); got != 2 || !strings.Contains(stderr.String(), "schema.sql") {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
}

func TestGraphQLTypeRatchet(t *testing.T) {
	for _, tc := range []struct {
		name       string
		definition string
		exit       int
		added      string
	}{
		{"unchanged", "type ZExisting { id: ID! }\n", 0, ""},
		{"shrink", "", 0, ""},
		{"rename without growth", "type Renamed { id: ID! }\n", 0, ""},
		{"single added type", "type ZExisting { id: ID! }\ntype AAdded { id: ID! }\n", 1, "[AAdded]"},
		{"duplicate definition", "type ZExisting { id: ID! }\ntype ZExisting { id: ID! }\n", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := typeRunFixture(t)
			path := filepath.Join(dir, "graphql", "types.graphql")
			if err := os.WriteFile(path, []byte("type ZExisting { id: ID! }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := run(true, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
				t.Fatalf("initial baseline update exit=%d", got)
			}
			if err := os.WriteFile(path, []byte(tc.definition), 0o600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			if got := run(false, &bytes.Buffer{}, &stderr); got != tc.exit {
				t.Fatalf("exit=%d want=%d stderr=%q", got, tc.exit, stderr.String())
			}
			if tc.added != "" && !strings.Contains(stderr.String(), "added types: "+tc.added) {
				t.Fatalf("missing exact added names: %q", stderr.String())
			}
		})
	}
}

func TestGraphQLTypeRatchetReviewedUpdate(t *testing.T) {
	dir := typeRunFixture(t)
	writeCounts(t)
	var definitions strings.Builder
	for n := 9; n >= 0; n-- {
		fmt.Fprintf(&definitions, "type Added%d { id: ID! }\n", n)
	}
	if err := os.WriteFile(filepath.Join(dir, "graphql", "types.graphql"), []byte(definitions.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run(false, &bytes.Buffer{}, &stderr); got != 1 {
		t.Fatalf("ten-type growth exit=%d stderr=%q", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "added types: [Added0 Added1 Added2 Added3 Added4 Added5 Added6 Added7 Added8 Added9]") {
		t.Fatalf("missing sorted added names: %q", stderr.String())
	}
	if got := run(true, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
		t.Fatalf("reviewed baseline update exit=%d", got)
	}
	b, err := fs.ReadFile(os.DirFS(dir), "counts.json")
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		Count int      `json:"graphql_types"`
		Names []string `json:"graphql_type_names"`
	}
	if err := json.Unmarshal(b, &baseline); err != nil {
		t.Fatal(err)
	}
	if baseline.Count != 10 || strings.Join(baseline.Names, ",") != "Added0,Added1,Added2,Added3,Added4,Added5,Added6,Added7,Added8,Added9" {
		t.Fatalf("baseline count=%d names=%v", baseline.Count, baseline.Names)
	}
	if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
		t.Fatalf("reviewed growth exit=%d", got)
	}
}

func TestGraphQLTypeRatchetRejectsInconsistentBaseline(t *testing.T) {
	typeRunFixture(t)
	if err := os.WriteFile(baselineFile, []byte(`{"graphql_types": 10, "graphql_type_names": ["Existing"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if got := run(false, &bytes.Buffer{}, &stderr); got != 1 || !strings.Contains(stderr.String(), "baseline count 10 differs from its 1 recorded names") {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
}

func TestRunReportsMissingDomainInput(t *testing.T) {
	dir := typeRunFixture(t)
	if err := os.RemoveAll(filepath.Join(dir, "domain")); err != nil {
		t.Fatal(err)
	}
	if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 2 {
		t.Fatalf("missing domain exit=%d", got)
	}
}

func TestCollectTablesReadsEveryMigrationSQLFile(t *testing.T) {
	typeRunFixture(t)
	if err := os.WriteFile(filepath.Join(migrationDir, "0001_staging.down.sql"), []byte("CREATE UNLOGGED TABLE staging.audit_events (id uuid);\nCREATE TABLE staging.audit_events_part PARTITION OF staging.audit_events FOR VALUES IN ('x');"), 0o600); err != nil {
		t.Fatal(err)
	}
	tables, err := collectTables()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(tables, ",") != "audit_events" {
		t.Fatalf("tables=%v", tables)
	}
}

func TestRunAcceptsProvenTable(t *testing.T) {
	typeRunFixture(t)
	if err := os.WriteFile(ddlFile, []byte("CREATE TABLE events (id uuid);"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCounts(t)
	if err := os.WriteFile(proofsFile, []byte("## events\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(false, &bytes.Buffer{}, &bytes.Buffer{}); got != 0 {
		t.Fatalf("proven table exit=%d", got)
	}
}

func TestCollectorsRejectUnreadableDiscoveredFiles(t *testing.T) {
	t.Run("migration", func(t *testing.T) {
		typeRunFixture(t)
		if err := os.Symlink(filepath.Join(migrationDir, "missing.sql"), filepath.Join(migrationDir, "0001_missing.sql")); err != nil {
			t.Fatal(err)
		}
		if _, err := collectTables(); err == nil {
			t.Fatal("unreadable migration accepted")
		}
	})
	t.Run("graphql", func(t *testing.T) {
		typeRunFixture(t)
		if err := os.Symlink(filepath.Join(filepath.Dir(sdlGlob), "missing.graphql"), filepath.Join(filepath.Dir(sdlGlob), "broken.graphql")); err != nil {
			t.Fatal(err)
		}
		if _, err := collectGraphQLTypes(); err == nil {
			t.Fatal("unreadable graphql file accepted")
		}
	})
	if _, err := graphqlFiles("\x00"); err == nil {
		t.Fatal("invalid graphql root accepted")
	}
}

func typeRunFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldDDL, oldMigration, oldSDL, oldDomain, oldBaseline, oldProofs := ddlFile, migrationDir, sdlGlob, domainDir, baselineFile, proofsFile
	t.Cleanup(func() {
		ddlFile, migrationDir, sdlGlob, domainDir, baselineFile, proofsFile = oldDDL, oldMigration, oldSDL, oldDomain, oldBaseline, oldProofs
	})
	ddlFile, migrationDir = filepath.Join(dir, "schema.sql"), filepath.Join(dir, "migrations")
	sdlGlob, domainDir = filepath.Join(dir, "graphql", "*.graphql"), filepath.Join(dir, "domain")
	baselineFile, proofsFile = filepath.Join(dir, "counts.json"), filepath.Join(dir, "proofs.md")
	for _, path := range []string{migrationDir, filepath.Dir(sdlGlob), domainDir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(ddlFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeCounts(t *testing.T) {
	t.Helper()
	contents, err := json.Marshal(counts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baselineFile, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateTableCountsQualifiedTemporaryTables(t *testing.T) {
	for _, statement := range []string{
		"CREATE UNLOGGED TABLE audit.events (id uuid)",
		"CREATE TEMP TABLE session_items (id uuid)",
		"CREATE TEMPORARY TABLE IF NOT EXISTS staging.items (id uuid)",
	} {
		matches := createTable.FindAllStringSubmatch(statement, -1)
		if len(matches) != 1 || matches[0][1] == "" {
			t.Fatalf("table was not counted: %q", statement)
		}
	}
}

func TestGraphQLFilesRecurses(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "fixture.graphql"), []byte("type Fixture { id: ID! }"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := graphqlFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != filepath.Join(nested, "fixture.graphql") {
		t.Fatalf("files = %v, want nested fixture", files)
	}
}
