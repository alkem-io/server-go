package seed

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const configRows = "entity_type\toptions\tread_projection\n" +
	"platform\t{\"audit_categories\":{\"mutation\":{\"pii_keys\":[\"email\"],\"read\":[\"READ\"]},\"system\":{\"read\":[\"UPDATE\"]}}}\t()\n" +
	"user\t{}\t({(core|tags,{tags}),(core|locale,{locale})})\n"

func seedFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	// Tables with no sample rows still have to appear in the migration's boundary.
	emptyTables := strings.Fields("agent:id agent_config_secret_path:kind ai_engine:name credential:actor_id " +
		"delete_blocker_kind:kind eligibility_rule:id entity_list_order:kind entity_type_allowed_hierarchy:parent_type " +
		"grant_rule:id implication:id license_plan:name lifecycle_state:kind lifecycle_transition:kind " +
		"platform_actor_seed:handle post_kind:kind profile:entity_id reserved_handle:scope retention_policy:family " +
		"storage_bucket:entity_id template_kind:kind template_slot:slot")
	tables := map[string]string{
		"attribute_type":          "name\tnamespace\tkind\tbasis\ntags\tcore\tchoice_set\tfixture only\nlocale\tcore\tsettings\tfixture only\n",
		"entity_type_config":      configRows,
		"credential_allowed_role": "resource_type\trole\nuser\towner\n",
		"entity":                  "id\tentity_type\thandle\tcreated_by\n00000000-0000-0000-0000-000000000001\tplatform\t\\N\t\n",
		"entity_attribute":        "entity_id\tattribute_type_id\tvalue\n00000000-0000-0000-0000-000000000001\tcore.locale\t{\"name\":\"O'Reilly\"}\n",
		"choice_set":              "attribute_type_id\tname\ncore|tags\tshared\n",
		"choice":                  "choice_set_id\tvalue\ncore|tags||shared\tone\ncore|tags|00000000-0000-0000-0000-000000000001|owned\ttwo\n",
		"condition_group":         "id\nactive\nprivate\n",
		"predicate": "id\tgroup_id\tfact\tvalues\n" +
			"privacy\tprivate\tprivacy\t{private,registered}\n" +
			"member\tactive\tallow_subspaces\t{false,true}\nkind\tactive\tentity_kind\t{vc}\n",
		"criterion":             "id\tcondition\nreader\tprivate\nmember\tactive\n",
		"criterion_requirement": "criterion\trequired\nreader\tmember\n",
		"inheritance":           "id\tcondition\texcluded\nall_but_update\tactive\tALL-{UPDATE}\n",
		"authz_path_step":       "relation\tvariant\tordinal\tkind\twhile_condition\nroot\t1\t1\tparent\tactive\n",
		"fact_type":             "fact_id\nprivacy\n",
	}
	for _, entry := range emptyTables {
		table, column, _ := strings.Cut(entry, ":")
		tables[table] = column + "\n"
	}

	var boundary, inventory strings.Builder
	boundary.WriteString("object\tboundary\npost\tinstance\nuser\tbootstrap+instance\n")
	inventory.WriteString("object\tkind\towner\tboundary\tfiles\nauthz_privilege\tenum\t\t\trules-vocab/vocab-authz_privilege.tsv\n")
	for table, contents := range tables {
		class, files := "migrate", table+".tsv"
		switch table {
		case "entity_type_config":
			files += "; audit_category.tsv"
		case "license_plan":
			files += "; platform/bootstrap/license_plan.tsv"
			class = "migrate+instance"
		}
		boundary.WriteString(table + "\t" + class + "\n")
		inventory.WriteString(table + "\ttable\t\t\t" + files + "\n")
		writeFixture(t, root, table+".tsv", contents)
	}
	writeFixture(t, root, "application/boundary.tsv", boundary.String())
	writeFixture(t, root, "inventory.tsv", inventory.String())
	writeFixture(t, root, "audit_category.tsv", "name\tread\tpii_keys\nmutation\t[\"READ\"]\t[\"email\"]\nsystem\t[\"UPDATE\"]\t\n")
	writeFixture(t, root, "rules-vocab/vocab-authz_fact_name.tsv", "name\tkind\nprivacy\tstring\nallow_subspaces\tboolean\n")
	writeFixture(t, root, "rules-vocab/vocab-authz_privilege.tsv", "name\nREAD\nUPDATE\nCREATE\n")
	return root
}

func writeFixture(t *testing.T, root, rel, contents string) {
	t.Helper()
	path := filepath.Join(root, Dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600)) // #nosec G703 -- fixture paths are fixed beneath t.TempDir.
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- checked-in golden files and files created in t.TempDir.
	require.NoError(t, err)
	return data
}

func TestRenderSeed(t *testing.T) {
	root := seedFixture(t)
	section, check, err := Render(root)
	require.NoError(t, err)

	for file, output := range map[string]string{"seed.sql.golden": section, "check.sql.golden": check} {
		require.Equal(t, string(readTestFile(t, filepath.Join("testdata", file))), output, file)
	}
	require.Less(t, strings.Index(section, "INSERT INTO public.attribute_type"), strings.Index(section, "INSERT INTO public.entity_type_config"))
	require.Contains(t, section, "(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text")
	require.Contains(t, section, "(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='locale')::text")
	require.NotContains(t, section, "core|tags")

	secondSection, secondCheck, err := Render(seedFixture(t))
	require.NoError(t, err)
	require.Equal(t, section, secondSection)
	require.Equal(t, check, secondCheck)

	header, rows, err := Table(root, "attribute_type")
	require.NoError(t, err)
	require.Equal(t, []string{"name", "namespace", "kind", "basis"}, header)
	require.Equal(t, [][]string{{"tags", "core", "choice_set", "fixture only"}, {"locale", "core", "settings", "fixture only"}}, rows)
	_, _, err = Table(root, "unlisted")
	require.ErrorContains(t, err, "no row file for unlisted")
}

func TestRenderRejectsInvalidSeed(t *testing.T) {
	tests := []struct {
		name, file, old, replacement, message string
	}{
		{"unknown attribute", "entity_type_config.tsv", "core|locale", "core|missing", `unknown attribute type "core|missing"`},
		{"malformed attribute key", "choice_set.tsv", "core|tags", "tags", `attribute key "tags"`},
		{"malformed choice set key", "choice.tsv", "core|tags||shared", "core|tags|shared", `choice set key "core|tags|shared"`},
		{"unknown group", "predicate.tsv", "privacy\tprivate\t", "privacy\tmissing\t", `unknown condition_group key "missing"`},
		{"duplicate ordinal", "condition_group.tsv", "\nprivate\n", "\nactive\n", `condition_group: duplicate key "active"`},
		{"malformed predicate set", "predicate.tsv", "{false,true}", "false,true", `value set "false,true"`},
		{"unknown scalar kind", "rules-vocab/vocab-authz_fact_name.tsv", "boolean", "array", `fact allow_subspaces has value kind "array"`},
		{"malformed privilege exclusion", "inheritance.tsv", "ALL-{UPDATE}", "ALL-UPDATE", `excluded "ALL-UPDATE"`},
		{"malformed vocab row", "rules-vocab/vocab-authz_privilege.tsv", "READ", "READ\textra", "row 2 has 2 cells, header 1"},
		{"boundary mismatch", "application/boundary.tsv", "attribute_type\tmigrate", "attribute_type\tinstance", "differ from the render order"},
		{"missing attribute header", "attribute_type.tsv", "namespace\t", "section\t", "attribute_type file lacks namespace or name"},
		{"duplicate row source", "inventory.tsv", "entity.tsv", "entity.tsv; other.tsv", "entity has 2 row files"},
		{"missing audit source declaration", "inventory.tsv", "; audit_category.tsv", "", "expects the audit-category file"},
		{"missing audit file", "audit_category.tsv", "", "", "audit_category.tsv: no such file"},
		{"no platform in config", "entity_type_config.tsv", "platform\t", "space\t", "no platform row"},
		{"bad platform options", "entity_type_config.tsv", `{"audit_categories":{`, `{`, "invalid character"},
		{"audit mismatch", "audit_category.tsv", `["email"]`, `["name"]`, "differs from the platform options.audit_categories"},
		{"missing ordinal file", "condition_group.tsv", "", "", "condition_group.tsv: no such file"},
		{"missing boundary", "application/boundary.tsv", "", "", "boundary.tsv: no such file"},
		{"missing inventory", "inventory.tsv", "", "", "inventory.tsv: no such file"},
		{"missing fact vocab", "rules-vocab/vocab-authz_fact_name.tsv", "", "", "vocab-authz_fact_name.tsv: no such file"},
		{"undeclared fact kind", "fact_type.tsv", "privacy", "visibility", "row 2 fact_id: no value kind"},
		{"missing privilege vocab", "rules-vocab/vocab-authz_privilege.tsv", "", "", "vocab-authz_privilege.tsv: no such file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := seedFixture(t)
			path := filepath.Join(root, Dir, tt.file)
			if tt.old == "" {
				require.NoError(t, os.Remove(path))
			} else {
				before := string(readTestFile(t, path))
				require.Contains(t, before, tt.old)
				writeFixture(t, root, tt.file, strings.Replace(before, tt.old, tt.replacement, 1))
			}
			section, check, err := Render(root)
			require.ErrorContains(t, err, tt.message)
			require.Empty(t, section)
			require.Empty(t, check)
		})
	}
}

func TestCheckMigrationReportsStaleWithoutWriting(t *testing.T) {
	root := seedFixture(t)
	path := filepath.Join(root, Dir, "platform/bootstrap")
	require.NoError(t, os.CopyFS(path, os.DirFS("../bootcatalog/testdata/input")))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal/bootstrap"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "migrations"), 0o750))
	migration := filepath.Join(root, "migrations/0001_initial.up.sql")
	require.NoError(t, os.WriteFile(migration, []byte("-- frozen release\n"), 0o600))
	schema := filepath.Join(root, "db/schema.sql")
	require.NoError(t, os.MkdirAll(filepath.Dir(schema), 0o750))
	require.NoError(t, os.WriteFile(schema, []byte("BEGIN;\n"+Begin+"\n"+End+"\nCOMMIT;\n"), 0o600))

	exe := filepath.Join(t.TempDir(), "gen-migration")
	build, err := exec.CommandContext(t.Context(), "go", "build", "-o", exe, "..").CombinedOutput() // #nosec G204 -- fixed generator package, binary written to a test directory.
	require.NoError(t, err, "%s", build)
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), exe, args...) // #nosec G204 -- the locally built generator and test arguments above.
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run()
	require.NoError(t, err, "%s", out)
	require.Equal(t, "-- frozen release\n", string(readTestFile(t, migration)))
	out, err = run("-check")
	require.NoError(t, err, "%s", out)
	require.Contains(t, out, "gen-migration: up to date")

	generated := []string{schema, migration, filepath.Join(root, "internal/bootstrap/catalog.gen.go")}
	before := make(map[string][]byte, len(generated))
	for _, path := range generated {
		before[path] = readTestFile(t, path)
	}
	writeFixture(t, root, "attribute_type.tsv", "name\tnamespace\tkind\ntags\tcore\tchoice_set\nlocale\tcore\tsettings\nextra\tcore\tsettings\n")
	out, err = run("-check")
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode(), "%s", out)
	require.Contains(t, out, "schema.sql seed section is stale")
	for _, path := range generated {
		require.Equal(t, before[path], readTestFile(t, path), path)
	}
}

func TestRenderKeepsTheIDsOfRowsAfterARetiredOne(t *testing.T) {
	root := seedFixture(t)
	writeFixture(t, root, "condition_group.tsv", "id\nactive\nretired:old\nprivate\n")
	section, check, err := Render(root)
	require.NoError(t, err)
	require.Contains(t, section, "-- condition_group: condition_group.tsv (2 rows)\nINSERT INTO public.condition_group (id) VALUES\n (1),\n (3);")
	require.Contains(t, section, "(1,3,'privacy',")
	require.Contains(t, check, "INSERT INTO seed_expect_condition_group (id) VALUES\n (1),\n (3);")

	writeFixture(t, root, "criterion.tsv", "id\tcondition\nreader\tretired:old\n")
	_, _, err = Render(root)
	require.ErrorContains(t, err, `unknown condition_group key "retired:old"`)
}
