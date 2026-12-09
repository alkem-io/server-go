package classify

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// Class is the validity class of a legacy row the legacy code's own rules refuse (map/decisions/D1.md).
type Class string

const (
	Orphaned    Class = "orphaned"
	BugHeritage Class = "bug-heritage"
	Refused     Class = "refused"
)

// Rule selects, from one legacy table, the `id` of every row in one class. Orphan rules read parents through
// the `admitted` schema, so a row whose required owner is itself orphaned is orphaned too.
type Rule struct {
	Table string
	Name  string
	Class Class
	Cite  string
	SQL   string
}

// RuleSet is the declared classification scope: every table with a rules file is classified, the others are not.
type RuleSet struct {
	Tables []string
	Rules  []Rule
}

//go:embed rules/*.sql
var embedded embed.FS

func Declared() (RuleSet, error) {
	return Parse(embedded, "rules")
}

// Parse reads one `<table>.sql` per classified table. A file holds `-- valid:` (no rule refuses any row) or
// rules, each opened by `-- rule:` and carrying `-- class:`, `-- why:` and `-- cite:` before its SELECT.
func Parse(fsys fs.FS, dir string) (RuleSet, error) {
	files, err := fs.Glob(fsys, path.Join(dir, "*.sql"))
	if err != nil {
		return RuleSet{}, fmt.Errorf("list rules: %w", err)
	}
	sort.Strings(files)
	var set RuleSet
	ids := map[string]bool{}
	for _, file := range files {
		raw, err := fs.ReadFile(fsys, file)
		if err != nil {
			return RuleSet{}, fmt.Errorf("read %s: %w", file, err)
		}
		table := strings.TrimSuffix(path.Base(file), ".sql")
		rules, err := parseFile(table, string(raw))
		if err != nil {
			return RuleSet{}, fmt.Errorf("%s: %w", file, err)
		}
		for _, r := range rules {
			if ids[r.Name] {
				return RuleSet{}, fmt.Errorf("%s: rule %s declared twice", file, r.Name)
			}
			ids[r.Name] = true
		}
		set.Tables = append(set.Tables, table)
		set.Rules = append(set.Rules, rules...)
	}
	if len(set.Tables) == 0 {
		return RuleSet{}, fmt.Errorf("no rules files under %s", dir)
	}
	return set, nil
}

func parseFile(table, text string) ([]Rule, error) {
	blocks := strings.Split("\n"+text, "\n-- rule:")
	headers, err := headerBlock(strings.Split(blocks[0], "\n"), "SQL outside a rule")
	if err != nil {
		return nil, err
	}
	_, valid := headers["valid"]
	if valid == (len(blocks) > 1) {
		return nil, fmt.Errorf("declare either -- valid: (no refusing rule) or at least one rule, not both")
	}
	if valid && headers["cite"] == "" {
		return nil, fmt.Errorf("-- valid: needs a -- cite: (validity is the legacy code's rule, cited)")
	}
	rules := make([]Rule, 0, len(blocks)-1)
	for _, block := range blocks[1:] {
		lines := strings.Split(block, "\n")
		r := Rule{Table: table, Name: strings.TrimSpace(lines[0])}
		n := 1
		for n < len(lines) && isHeader(lines[n]) {
			n++
		}
		h, err := headerBlock(lines[1:n], "")
		if err != nil {
			return nil, fmt.Errorf("rule %s: %w", r.Name, err)
		}
		r.Class, r.Cite = Class(h["class"]), h["cite"]
		r.SQL = strings.TrimSuffix(strings.TrimSpace(strings.Join(lines[n:], "\n")), ";")
		switch {
		case r.Class != Orphaned && r.Class != BugHeritage && r.Class != Refused:
			return nil, fmt.Errorf("rule %s: class %q is not %s, %s or %s", r.Name, r.Class, Orphaned, BugHeritage, Refused)
		case r.Cite == "":
			return nil, fmt.Errorf("rule %s: no -- cite: (validity is the legacy code's rule, cited)", r.Name)
		case r.SQL == "":
			return nil, fmt.Errorf("rule %s: no SELECT", r.Name)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

var headerKeys = map[string]bool{"valid": true, "class": true, "why": true, "cite": true}

func isHeader(line string) bool {
	key, _, ok := strings.Cut(strings.TrimPrefix(line, "-- "), ":")
	return strings.HasPrefix(line, "-- ") && ok && headerKeys[key]
}

// headerBlock reads `-- key: value` lines; other comments and blank lines pass, anything else is refused.
func headerBlock(lines []string, refusal string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range lines {
		switch {
		case isHeader(line):
			key, value, _ := strings.Cut(strings.TrimPrefix(line, "-- "), ":")
			out[key] = strings.TrimSpace(value)
		case strings.TrimSpace(line) == "" || strings.HasPrefix(line, "--"):
		default:
			return nil, fmt.Errorf("%s: %q", refusal, line)
		}
	}
	return out, nil
}
