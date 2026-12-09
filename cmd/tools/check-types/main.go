// check-types: the type-count gate of the extension-by-data rule.
//
// Counts tables (domain-model DDL + migrations), GraphQL object types, and Go
// domain packages, compares them with the committed baseline
// (db/type-counts.json), and requires every table that is
// not in the baseline to have a proof paragraph in
// db/proofs.md ("## <table>" heading). Growth without a
// proof or a reviewed GraphQL baseline update fails; shrinkage always passes.
//
//	go run ./cmd/tools/check-types            # gate
//	go run ./cmd/tools/check-types -update    # accept current counts as baseline
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var (
	ddlFile      = "db/schema.sql"
	migrationDir = "migrations"
	sdlGlob      = "internal/adapter/graphql/schema/*.graphql"
	domainDir    = "internal/domain"
	baselineFile = "db/type-counts.json"
	proofsFile   = "db/proofs.md"
)

type counts struct {
	Tables           []string `json:"tables"`
	GraphQLTypes     int      `json:"graphql_types"`
	GraphQLTypeNames []string `json:"graphql_type_names"`
	DomainPackages   int      `json:"domain_packages"`
}

var (
	createTable  = regexp.MustCompile(`(?im)^\s*CREATE\s+(?:(?:UNLOGGED|TEMP|TEMPORARY)\s+)?TABLE(?:\s+IF\s+NOT\s+EXISTS)?\s+(?:"?[a-z_][a-z0-9_]*"?\s*\.\s*)?"?([a-z_][a-z0-9_]*)"?\s*\(`)
	scratchTable = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:TEMP(?:ORARY)?\s+TABLE\b|(?:UNLOGGED\s+)?TABLE(?:\s+IF\s+NOT\s+EXISTS)?\s*(?:pg_temp|(?-i:"pg_temp"))\s*\.)`)
	partitionOf  = regexp.MustCompile(`(?im)^\s*CREATE\s+(?:(?:UNLOGGED|TEMP|TEMPORARY)\s+)?TABLE\s+(?:"?[a-z_][a-z0-9_]*"?\s*\.\s*)?"?([a-z_][a-z0-9_]*)"?\s+PARTITION\s+OF`)
	sdlType      = regexp.MustCompile(`(?m)^(?:type|interface|union|input|enum)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	proofHead    = regexp.MustCompile(`(?m)^##\s+` + "`?" + `([a-z_][a-z0-9_]*)` + "`?" + `\s*$`)
)

func main() {
	update := flag.Bool("update", false, "write the current counts as the new baseline")
	flag.Parse()
	os.Exit(run(*update, os.Stdout, os.Stderr))
}

func run(update bool, stdout, stderr io.Writer) int {
	cur, err := collect()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "check-types:", err)
		return 2
	}
	if update {
		b, _ := json.MarshalIndent(cur, "", "  ")
		if err := os.WriteFile(baselineFile, append(b, '\n'), 0o600); err != nil {
			_, _ = fmt.Fprintln(stderr, "check-types:", err)
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "check-types: baseline updated (%d tables, %d graphql types, %d domain packages)\n", len(cur.Tables), cur.GraphQLTypes, cur.DomainPackages)
		return 0
	}
	var base counts
	if b, err := os.ReadFile(baselineFile); err == nil {
		if err := json.Unmarshal(b, &base); err != nil {
			_, _ = fmt.Fprintln(stderr, "check-types:", err)
			return 2
		}
	}
	proofs := map[string]bool{}
	if b, err := os.ReadFile(proofsFile); err == nil {
		for _, m := range proofHead.FindAllStringSubmatch(string(b), -1) {
			proofs[m[1]] = true
		}
	}
	baseSet := map[string]bool{}
	for _, t := range base.Tables {
		baseSet[t] = true
	}
	var unproven []string
	for _, t := range cur.Tables {
		if !baseSet[t] && !proofs[t] {
			unproven = append(unproven, t)
		}
	}
	_, _ = fmt.Fprintf(stdout, "check-types: tables %d (baseline %d), graphql types %d (baseline %d), domain packages %d (baseline %d)\n",
		len(cur.Tables), len(base.Tables), cur.GraphQLTypes, base.GraphQLTypes, cur.DomainPackages, base.DomainPackages)
	if len(unproven) > 0 {
		_, _ = fmt.Fprintf(stderr, "new tables without a proof in %s: %v\n(add a '## <table>' section answering the bucket test: sorted/filtered/joined? FK/navigable id? aggregated? own authorization? lifecycle? — else it is a row or an attribute)\n", proofsFile, unproven)
		return 1
	}
	if err := checkGraphQLTypes(cur, base); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if cur.DomainPackages > base.DomainPackages {
		_, _ = fmt.Fprintf(stderr, "domain packages grew over the baseline (%d → %d): add the package count deliberately with -update\n", base.DomainPackages, cur.DomainPackages)
		return 1
	}
	return 0
}

func checkGraphQLTypes(cur, base counts) error {
	if base.GraphQLTypes != len(base.GraphQLTypeNames) {
		return fmt.Errorf("graphql baseline count %d differs from its %d recorded names: run -update and review the baseline", base.GraphQLTypes, len(base.GraphQLTypeNames))
	}
	if cur.GraphQLTypes <= base.GraphQLTypes {
		return nil
	}
	added := make([]string, 0, cur.GraphQLTypes-base.GraphQLTypes)
	for _, name := range cur.GraphQLTypeNames {
		if !slices.Contains(base.GraphQLTypeNames, name) {
			added = append(added, name)
		}
	}
	return fmt.Errorf("graphql types grew over the baseline (%d → %d); added types: %v — concise-surface rule: justify in the PR and run -update", base.GraphQLTypes, cur.GraphQLTypes, added)
}

func collect() (counts, error) {
	tables, err := collectTables()
	if err != nil {
		return counts{}, err
	}
	types, err := collectGraphQLTypes()
	if err != nil {
		return counts{}, err
	}
	packages, err := countDomainPackages()
	if err != nil {
		return counts{}, err
	}
	return counts{Tables: tables, GraphQLTypes: len(types), GraphQLTypeNames: types, DomainPackages: packages}, nil
}

func collectTables() ([]string, error) {
	seen := map[string]bool{}
	var tables []string
	add := func(src string) {
		parts := map[string]bool{}
		for _, m := range partitionOf.FindAllStringSubmatch(src, -1) {
			parts[m[1]] = true
		}
		for _, m := range createTable.FindAllStringSubmatch(src, -1) {
			if !scratchTable.MatchString(m[0]) && !parts[m[1]] && !seen[m[1]] {
				seen[m[1]] = true
				tables = append(tables, m[1])
			}
		}
	}
	b, err := os.ReadFile(ddlFile)
	if err != nil {
		return nil, err
	}
	add(string(b))
	migrations, err := filepath.Glob(filepath.Join(migrationDir, "*.sql"))
	if err != nil {
		return nil, err
	}
	for _, f := range migrations {
		b, err := os.ReadFile(f) //nolint:gosec // migrations glob
		if err != nil {
			return nil, err
		}
		add(string(b))
	}
	sort.Strings(tables)
	return tables, nil
}

func collectGraphQLTypes() ([]string, error) {
	files, err := graphqlFiles(filepath.Dir(filepath.Dir(sdlGlob)))
	if err != nil {
		return nil, err
	}
	types := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // SDL glob
		if err != nil {
			return nil, err
		}
		for _, m := range sdlType.FindAllStringSubmatch(string(b), -1) {
			types[m[1]] = true
		}
	}
	names := make([]string, 0, len(types))
	for name := range types {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func countDomainPackages() (int, error) {
	entries, err := os.ReadDir(domainDir)
	if err != nil {
		return 0, err
	}
	packages := 0
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			packages++
		}
	}
	return packages, nil
}

func graphqlFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".graphql") {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}
