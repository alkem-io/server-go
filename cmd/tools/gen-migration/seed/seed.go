// Package seed renders the golang-migrate rows (db/seed) into the
// generated seed section of db/schema.sql. The row files are the
// single source; the section and the schema check's comparison are both rendered from them.
package seed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Section markers in schema.sql; the renderer owns the lines between them.
const (
	Begin = "-- BEGIN GENERATED SEED (cmd/tools/gen-migration from db/seed) --"
	End   = "-- END GENERATED SEED --"
)

// Dir is the spec folder holding the row files, relative to the repository root.
const Dir = "db/seed"

// order is the insertion order of the golang-migrate tables: registry declarations, the
// platform's graph rows, then the rule set, which
// names those rows. Every table application/boundary.tsv classes migrate is listed once.
// attribute_type precedes entity_type_config, whose read projection names attribute types by natural key.
var order = []string{
	"attribute_type", "entity_type_config+credential_allowed_role", "entity_type_allowed_hierarchy", "entity_list_order", "delete_blocker_kind",
	"fact_type", "post_kind", "template_kind", "template_slot",
	"lifecycle_state", "lifecycle_transition", "ai_engine", "agent_config_secret_path", "platform_actor_seed",
	"retention_policy", "reserved_handle", "license_plan",
	"entity", "profile", "storage_bucket", "agent", "credential", "entity_attribute", "choice_set", "choice",
	"condition_group", "predicate", "criterion", "criterion_requirement", "grant_rule", "inheritance",
	"implication", "eligibility_rule", "authz_path_step",
}

// ordinal tables carry bigint ids the files write as natural keys; ids are assigned in file order.
var ordinal = map[string]bool{
	"condition_group": true, "predicate": true, "criterion": true, "grant_rule": true,
	"inheritance": true, "implication": true, "eligibility_rule": true,
}

// refs names the columns whose cells are natural keys of another seeded row.
var refs = map[string]map[string]string{
	"predicate":             {"group_id": "condition_group"},
	"criterion":             {"condition": "condition_group"},
	"criterion_requirement": {"criterion": "criterion", "required": "criterion"},
	"grant_rule":            {"criterion": "criterion", "condition": "condition_group"},
	"inheritance":           {"condition": "condition_group"},
	"implication":           {"condition": "condition_group"},
	"eligibility_rule":      {"criterion": "criterion"},
	"authz_path_step":       {"origin_condition": "condition_group", "while_condition": "condition_group"},
}

// specOnly are file columns that document a row and are not DDL columns.
var specOnly = map[string]bool{"basis": true, "note": true, "needs": true}

type file struct {
	header []string
	rows   [][]string
}

type renderer struct {
	root  string
	files map[string][]string // table -> row files
	ids   map[string]map[string]int
	facts map[string]string // fact name -> value kind
	privs []string
	// attributes holds the natural keys namespace|name of the seeded attribute types.
	attributes map[string]bool
}

// Render returns the seed section body (without the markers) and the schema-check SQL that
// compares a freshly migrated database with the same rows.
func Render(root string) (section, check string, err error) {
	r := &renderer{root: root, ids: map[string]map[string]int{}}
	if err = r.load(); err != nil {
		return "", "", err
	}
	var s, c bytes.Buffer
	fmt.Fprintf(&s, "-- Rendered from %s by cmd/tools/gen-migration; edit the row files, then `make gen-migration`.\n", Dir)
	for _, step := range order {
		var inserts []string
		for _, t := range strings.Split(step, "+") {
			ins, err := r.table(&s, &c, t)
			if err != nil {
				return "", "", fmt.Errorf("%s: %w", t, err)
			}
			if ins != "" {
				inserts = append(inserts, ins)
			}
		}
		writeStatement(&s, inserts)
	}
	if err = r.vocabCheck(&c); err != nil {
		return "", "", err
	}
	if err = r.instanceCheck(&c); err != nil {
		return "", "", err
	}
	return s.String(), c.String(), nil
}

func (r *renderer) load() error {
	boundary, err := r.read("application/boundary.tsv")
	if err != nil {
		return err
	}
	inventory, err := r.read("inventory.tsv")
	if err != nil {
		return err
	}
	r.files = map[string][]string{}
	for _, row := range inventory.rows {
		obj, kind, files := row[0], row[1], row[4]
		if kind != "table" {
			continue
		}
		for _, f := range strings.Split(files, "; ") {
			if f != "" && !strings.HasPrefix(f, "platform/bootstrap/") {
				r.files[obj] = append(r.files[obj], f)
			}
		}
	}
	var migrate []string
	for _, row := range boundary.rows {
		if row[1] == "migrate" || row[1] == "migrate+instance" {
			migrate = append(migrate, row[0])
		}
	}
	var want []string
	for _, step := range order {
		want = append(want, strings.Split(step, "+")...)
	}
	slices.Sort(want)
	slices.Sort(migrate)
	if !slices.Equal(want, migrate) {
		return fmt.Errorf("seed: migrate tables of application/boundary.tsv %v differ from the render order %v", migrate, want)
	}
	if err := r.loadVocab(); err != nil {
		return err
	}
	return r.loadIDs()
}

func (r *renderer) loadVocab() error {
	f, err := r.read("rules-vocab/vocab-authz_fact_name.tsv")
	if err != nil {
		return err
	}
	r.facts = map[string]string{}
	for _, row := range f.rows {
		r.facts[row[0]] = row[1]
	}
	p, err := r.read("rules-vocab/vocab-authz_privilege.tsv")
	if err != nil {
		return err
	}
	for _, row := range p.rows {
		r.privs = append(r.privs, row[0])
	}
	a, err := r.tableFile("attribute_type")
	if err != nil {
		return err
	}
	ns, name := slices.Index(a.header, "namespace"), slices.Index(a.header, "name")
	if ns < 0 || name < 0 {
		return fmt.Errorf("seed: attribute_type file lacks namespace or name")
	}
	r.attributes = map[string]bool{}
	for _, row := range a.rows {
		r.attributes[row[ns]+"|"+row[name]] = true
	}
	return nil
}

func (r *renderer) loadIDs() error {
	for t := range ordinal {
		f, err := r.tableFile(t)
		if err != nil {
			return err
		}
		m := map[string]int{}
		for i, row := range f.rows {
			if retired(row) {
				continue
			}
			if _, dup := m[row[0]]; dup {
				return fmt.Errorf("seed: %s: duplicate key %q", t, row[0])
			}
			m[row[0]] = i + 1
		}
		r.ids[t] = m
	}
	return nil
}

// retired is an ordinal row deleted by a migration after release: it keeps its id, so later rows keep theirs, and renders
// nothing.
func retired(row []string) bool { return strings.HasPrefix(row[0], "retired:") }

// tableFile reads the one row file of a table (entity_type_config's audit-category file is a
// second view of its platform options, checked equal in auditCategories).
func (r *renderer) tableFile(t string) (*file, error) {
	fs := r.files[t]
	if len(fs) == 0 {
		return nil, fmt.Errorf("seed: no row file for %s in inventory.tsv", t)
	}
	f, err := r.read(fs[0])
	if err != nil {
		return nil, err
	}
	if t == "entity_type_config" {
		return f, r.auditCategories(f, fs[1:])
	}
	if len(fs) > 1 {
		return nil, fmt.Errorf("seed: %s has %d row files", t, len(fs))
	}
	return f, nil
}

func (r *renderer) read(rel string) (*file, error) {
	b, err := os.ReadFile(filepath.Join(r.root, Dir, rel)) //nolint:gosec // repo-relative spec paths
	if err != nil {
		return nil, err
	}
	// The row files are plain tab-separated text with no quoting: JSON cells keep their own quotes.
	var out file
	for i, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		rec := strings.Split(line, "\t")
		if i == 0 {
			out.header = rec
			continue
		}
		if len(rec) != len(out.header) {
			return nil, fmt.Errorf("%s: row %d has %d cells, header %d", rel, i+1, len(rec), len(out.header))
		}
		out.rows = append(out.rows, rec)
	}
	return &out, nil
}

// writeStatement writes the inserts of one order step as one statement: tables a cross-table declaration validator
// reads together (entity_type_config with credential_allowed_role) are written by one data-modifying WITH, so the
// validator's statement-end check sees both.
func writeStatement(s *bytes.Buffer, inserts []string) {
	switch len(inserts) {
	case 0:
	case 1:
		s.WriteString(inserts[0] + ";\n")
	default:
		s.WriteString("WITH ")
		for i, ins := range inserts[:len(inserts)-1] {
			if i > 0 {
				s.WriteString(",\n")
			}
			fmt.Fprintf(s, "step_%d AS (\n%s\n RETURNING 1)", i, ins)
		}
		s.WriteString("\n" + inserts[len(inserts)-1] + ";\n")
	}
}

// table renders one table: its comment into s, its schema check into c, and returns its INSERT (no terminator).
func (r *renderer) table(s, c *bytes.Buffer, t string) (string, error) {
	f, err := r.tableFile(t)
	if err != nil {
		return "", err
	}
	var cols []int
	var names []string
	for i, h := range f.header {
		if !specOnly[h] {
			cols = append(cols, i)
			names = append(names, quoteIdent(h))
		}
	}
	// A fact type's value kind is rendered from its one source, the fact-name vocabulary.
	if t == "fact_type" {
		names = append(names, "value_kind")
	}
	values := make([]string, 0, len(f.rows))
	for i, row := range f.rows {
		if ordinal[t] && retired(row) {
			continue
		}
		cells := make([]string, 0, len(cols)+1)
		for _, ci := range cols {
			v, err := r.cell(t, f.header[ci], row, f.header, i)
			if err != nil {
				return "", fmt.Errorf("row %d %s: %w", i+2, f.header[ci], err)
			}
			cells = append(cells, v)
		}
		if t == "fact_type" {
			kind, ok := r.facts[row[slices.Index(f.header, "fact_id")]]
			if !ok {
				return "", fmt.Errorf("row %d fact_id: no value kind in rules-vocab/vocab-authz_fact_name.tsv", i+2)
			}
			cells = append(cells, quote(kind))
		}
		values = append(values, "("+strings.Join(cells, ",")+")")
	}
	fmt.Fprintf(s, "\n-- %s: %s (%d rows)\n", t, strings.Join(r.files[t], ", "), len(values))
	writeCheck(c, t, names, values)
	if len(values) == 0 {
		return "", nil
	}
	return fmt.Sprintf("INSERT INTO public.%s (%s) VALUES\n %s", quoteIdent(t), strings.Join(names, ","), strings.Join(values, ",\n ")), nil
}

// cell renders one cell as a SQL expression. \N is NULL and an empty cell leaves the column to its DDL default
// (NULL where it has none); every other value is a string literal coerced to the column type, except natural keys,
// which resolve to their row.
func (r *renderer) cell(t, col string, row, header []string, index int) (string, error) {
	v := row[slices.Index(header, col)]
	if ordinal[t] && col == "id" {
		return fmt.Sprint(index + 1), nil
	}
	switch v {
	case `\N`:
		return "NULL", nil
	case "":
		return "DEFAULT", nil
	}
	if target, ok := refs[t][col]; ok {
		id, ok := r.ids[target][v]
		if !ok {
			return "", fmt.Errorf("unknown %s key %q", target, v)
		}
		return fmt.Sprint(id), nil
	}
	return r.value(t, col, v, row, header)
}

// value renders a stated value: the cells whose file notation differs from the column's text input, else a literal.
func (r *renderer) value(t, col, v string, row, header []string) (string, error) {
	switch {
	case t == "predicate" && col == "values":
		return r.scalars(row[slices.Index(header, "fact")], v)
	case t == "inheritance" && col == "excluded" && strings.HasPrefix(v, "ALL-"):
		return r.allExcept(v)
	case t == "choice_set" && col == "attribute_type_id":
		return attributeID(strings.SplitN(v, "|", 2))
	case t == "choice" && col == "choice_set_id":
		return choiceSetID(v)
	case t == "entity_attribute" && col == "attribute_type_id":
		return attributeID(strings.SplitN(v, ".", 2))
	case t == "entity_type_config" && col == "read_projection":
		return r.projection(v)
	}
	return quote(v), nil
}

// attributeKey is an attribute type's natural key namespace|name inside a read projection's attribute bindings.
var attributeKey = regexp.MustCompile(`([a-z][a-z0-9_]*)\|([a-z][a-z0-9_]*)`)

// projection renders a read projection whose attribute bindings name their attribute type by natural key
// (rows compare by natural key, never by a generated id): each key resolves to the seeded row's id.
func (r *renderer) projection(v string) (string, error) {
	keys := attributeKey.FindAllStringSubmatchIndex(v, -1)
	if len(keys) == 0 {
		return quote(v), nil
	}
	parts := make([]string, 0, 2*len(keys)+1)
	last := 0
	for _, k := range keys {
		key := v[k[2]:k[3]] + "|" + v[k[4]:k[5]]
		if !r.attributes[key] {
			return "", fmt.Errorf("unknown attribute type %q", key)
		}
		id, err := attributeID([]string{v[k[2]:k[3]], v[k[4]:k[5]]})
		if err != nil {
			return "", err
		}
		parts = append(parts, quote(v[last:k[0]]), id+"::text")
		last = k[1]
	}
	parts = append(parts, quote(v[last:]))
	return "(" + strings.Join(parts, "||") + ")::public.authz_read_projection", nil
}

// scalars renders a predicate's value set {a,b} as authz_scalar values of the tested fact's
// kind (rules-vocab/vocab-authz_fact_name.tsv); type, kind and answer tests compare labels.
func (r *renderer) scalars(fact, set string) (string, error) {
	if !strings.HasPrefix(set, "{") || !strings.HasSuffix(set, "}") {
		return "", fmt.Errorf("value set %q", set)
	}
	kind := r.facts[fact]
	if kind == "" {
		kind = "string"
	}
	var out []string
	for _, v := range strings.Split(set[1:len(set)-1], ",") {
		switch kind {
		case "boolean":
			out = append(out, fmt.Sprintf("ROW('boolean',%s,NULL,NULL)::public.authz_scalar", quote(v)))
		case "string":
			out = append(out, fmt.Sprintf("ROW('string',NULL,NULL,%s)::public.authz_scalar", quote(v)))
		default:
			return "", fmt.Errorf("fact %s has value kind %q", fact, kind)
		}
	}
	return "ARRAY[" + strings.Join(out, ",") + "]", nil
}

// allExcept expands ALL-{X,...}: every authz_privilege label except the listed ones.
func (r *renderer) allExcept(v string) (string, error) {
	set := strings.TrimPrefix(v, "ALL-")
	if !strings.HasPrefix(set, "{") || !strings.HasSuffix(set, "}") {
		return "", fmt.Errorf("excluded %q", v)
	}
	skip := strings.Split(set[1:len(set)-1], ",")
	var out []string
	for _, p := range r.privs {
		if !slices.Contains(skip, p) {
			out = append(out, p)
		}
	}
	return quote("{" + strings.Join(out, ",") + "}"), nil
}

func attributeID(parts []string) (string, error) {
	if len(parts) != 2 {
		return "", fmt.Errorf("attribute key %q", strings.Join(parts, "|"))
	}
	return fmt.Sprintf("(SELECT a.id FROM public.attribute_type a WHERE a.namespace=%s AND a.name=%s)", quote(parts[0]), quote(parts[1])), nil
}

func choiceSetID(v string) (string, error) {
	p := strings.Split(v, "|")
	if len(p) != 4 {
		return "", fmt.Errorf("choice set key %q", v)
	}
	owner := "s.owner_entity_id IS NULL"
	if p[2] != "" {
		owner = "s.owner_entity_id=" + quote(p[2]) + "::uuid"
	}
	return fmt.Sprintf("(SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id"+
		" WHERE a.namespace=%s AND a.name=%s AND %s AND s.name=%s)", quote(p[0]), quote(p[1]), owner, quote(p[3])), nil
}

// auditCategories checks that the audit-category file states exactly the platform row's
// options.audit_categories, the one carrier both files describe.
func (r *renderer) auditCategories(cfg *file, extra []string) error {
	if len(extra) != 1 {
		return fmt.Errorf("seed: entity_type_config expects the audit-category file, got %v", extra)
	}
	ac, err := r.read(extra[0])
	if err != nil {
		return err
	}
	want := map[string]map[string]json.RawMessage{}
	for _, row := range ac.rows {
		v := map[string]json.RawMessage{"read": json.RawMessage(row[1])}
		if row[2] != "" {
			v["pii_keys"] = json.RawMessage(row[2])
		}
		want[row[0]] = v
	}
	for _, row := range cfg.rows {
		if row[slices.Index(cfg.header, "entity_type")] != "platform" {
			continue
		}
		var opts struct {
			AuditCategories map[string]map[string]json.RawMessage `json:"audit_categories"`
		}
		if err := json.Unmarshal([]byte(row[slices.Index(cfg.header, "options")]), &opts); err != nil {
			return err
		}
		if !sameJSON(opts.AuditCategories, want) {
			return fmt.Errorf("seed: %s differs from the platform options.audit_categories", extra[0])
		}
		return nil
	}
	return fmt.Errorf("seed: no platform row in entity_type_config")
}

func sameJSON(a, b any) bool {
	ja, ea := json.Marshal(a)
	jb, eb := json.Marshal(b)
	if ea != nil || eb != nil {
		return false
	}
	var x, y any
	if json.Unmarshal(ja, &x) != nil || json.Unmarshal(jb, &y) != nil {
		return false
	}
	nx, _ := json.Marshal(x)
	ny, _ := json.Marshal(y)
	return bytes.Equal(nx, ny)
}

func quote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func quoteIdent(v string) string {
	if v == "values" || v == "user" {
		return `"` + v + `"`
	}
	return v
}

// Table returns the header and rows of a golang-migrate table's row file, for generators that mirror the seed.
func Table(root, table string) ([]string, [][]string, error) {
	r := &renderer{root: root, ids: map[string]map[string]int{}}
	if err := r.load(); err != nil {
		return nil, nil, err
	}
	f, err := r.tableFile(table)
	if err != nil {
		return nil, nil, err
	}
	return f.header, f.rows, nil
}
