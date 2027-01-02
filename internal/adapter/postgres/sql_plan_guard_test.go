package postgres

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type planNode struct {
	Kind         string `json:"Node Type"`
	Schema       string
	Alias        string
	Relation     string `json:"Relation Name"`
	CTE          string `json:"CTE Name"`
	Function     string `json:"Function Name"`
	Index        string `json:"Index Name"`
	IndexCond    string `json:"Index Cond"`
	RecheckCond  string `json:"Recheck Cond"`
	Filter       string
	FunctionCall string     `json:"Function Call"`
	Relationship string     `json:"Parent Relationship"`
	Subplan      string     `json:"Subplan Name"`
	Loops        *float64   `json:"Actual Loops"`
	Rows         float64    `json:"Actual Rows"`
	Output       []string   `json:"Output"`
	Discarded    float64    `json:"Rows Removed by Filter"`
	Rechecked    float64    `json:"Rows Removed by Index Recheck"`
	Children     []planNode `json:"Plans"`
	SharedHit    int64      `json:"Shared Hit Blocks"`
	SharedRead   int64      `json:"Shared Read Blocks"`
	coveredRead  bool
}

func (n planNode) loops() float64 {
	if n.Loops == nil {
		return 0
	}
	return *n.Loops
}

type scanBranch struct {
	relation, alias, filter, scope string
}

type branchVisit struct {
	unique, neverRan bool
}

// Disabling sequential scans can change the access method without changing the
// SQL branch. Match its relation, deparsed alias, filter and plan scope.
func (n planNode) branch(scope string) (scanBranch, bool) {
	switch n.Kind {
	case "Seq Scan", "Index Scan", "Index Only Scan":
		return scanBranch{n.Relation, n.Alias, n.Filter, scope},
			n.Schema == "public" && n.Alias != "" && n.IndexCond == ""
	default:
		return scanBranch{}, false
	}
}

func (n planNode) visits(scope string, result map[scanBranch]branchVisit) {
	if n.Subplan != "" {
		scope = n.Subplan
	}
	if key, ok := n.branch(scope); ok {
		_, seen := result[key]
		result[key] = branchVisit{unique: !seen, neverRan: n.Loops != nil && n.loops() == 0}
	}
	for _, child := range n.Children {
		child.visits(scope, result)
	}
}

// These statements return the catalogue itself. The startup class below is
// independent of this list and is tied to the registry loader call stack.
var completeSetReads = map[string]string{
	"ReadPublicAIEngines": "ai_engine",
	"FileStorageTargets":  "storage_target",
	"SearchTypeRows":      "entity_type_config",
	"SearchHierarchyRows": "entity_type_allowed_hierarchy",
}

func (n planNode) returnsDeclaredSet(name string, generic bool) bool {
	relation, named := completeSetReads[name]
	if !named {
		return false
	}
	root := n
	if n.Kind == "Sort" && len(n.Children) == 1 {
		n = n.Children[0]
	}
	if n.Schema != "public" || n.Relation != relation || n.IndexCond != "" {
		return false
	}
	if generic {
		return n.cataloguePath(relation)
	}
	return root.loops() == 1 && n.matchesExecutedCatalogue(relation, root.Rows)
}

func (n planNode) matchesExecutedCatalogue(relation string, returned float64) bool {
	if n.loops() != 1 || n.Rows != returned || n.Rechecked != 0 {
		return false
	}
	if n.cataloguePath(relation) {
		return n.Discarded == 0
	}
	// A tiny storage fixture can discard one disabled target. Its generic
	// counterpart must still prove the exact enabled-set index path.
	return relation == "storage_target" && n.Kind == "Seq Scan" && len(n.Children) == 0 &&
		n.Filter == n.Alias+".enabled" && n.Discarded <= min(n.Rows, 1)
}

func (n planNode) cataloguePath(relation string) bool {
	const enabledIndex = "idx_storage_target_enabled"
	if n.Filter != "" {
		return false
	}
	switch n.Kind {
	case "Seq Scan", "Index Scan", "Index Only Scan":
		return len(n.Children) == 0 && (relation != "storage_target" || n.Index == enabledIndex)
	case "Bitmap Heap Scan":
		if len(n.Children) != 1 {
			return false
		}
		index := n.Children[0]
		if index.Kind != "Bitmap Index Scan" || index.IndexCond != "" || len(index.Children) != 0 {
			return false
		}
		if relation == "storage_target" {
			return n.RecheckCond == n.Alias+".enabled" && index.Index == enabledIndex
		}
		return n.RecheckCond == ""
	default:
		return false
	}
}

// PrepareFileBlob returns the targets CTE's array. Check its ordered input
// separately so a complete enabled set excuses only the carrier scan.
func (n planNode) fileTargetScope(generic bool) string {
	if !generic && !n.oneReturnedRow() {
		return ""
	}
	var array planNode
	returnsTargets := false
	for _, child := range n.Children {
		if child.Subplan == "CTE targets" {
			array = child
		}
		returnsTargets = returnsTargets || n.returnsTargetArrayFrom(child, generic)
	}
	if !returnsTargets || array.Kind != "Result" || len(array.Children) != 1 {
		return ""
	}
	input := array.Children[0]
	if input.Relationship != "InitPlan" || !slices.Contains(array.Output, "("+input.Subplan+").col1") {
		return ""
	}
	if !input.returnsDeclaredSet("FileStorageTargets", generic) {
		return ""
	}
	return input.Subplan
}

func (n planNode) oneReturnedRow() bool { return n.loops() == 1 && n.Rows == 1 }

func (n planNode) returnsTargetArrayFrom(child planNode, generic bool) bool {
	return child.Kind == "CTE Scan" && child.CTE == "targets" &&
		slices.Contains(n.Output, child.Alias+".names") && (generic || child.oneReturnedRow())
}

func (n planNode) publicScanViolation(generic, subplan, limited bool) bool {
	switch n.Kind {
	case "Seq Scan":
		return generic || n.loops() > 0
	case "Index Scan", "Index Only Scan":
		if n.IndexCond == "" && (!limited || n.Filter != "") {
			return generic || n.loops() > 0
		}
	case "Bitmap Heap Scan", "Tid Scan", "Tid Range Scan":
	default:
		return false
	}
	return subplan && n.loops() > 1
}

var requestArrayCall = regexp.MustCompile(`^unnest\(\$[1-9][0-9]*\)$`)

func (n planNode) emptyRequestExpansion() bool {
	// With no filter and the same bound array on every loop, zero output
	// proves that the expansion did not read any input keys.
	return n.Function == "unnest" && requestArrayCall.MatchString(n.FunctionCall) &&
		n.Filter == "" && n.Rows == 0 && n.Discarded == 0
}

func (n planNode) scanViolation(generic, subplan, limited bool) (string, bool) {
	switch n.Kind {
	case "CTE Scan", "Function Scan":
		relation := n.CTE + n.Function
		if relation == "" {
			relation = n.Alias
		}
		return relation, n.loops() > 1 && !n.emptyRequestExpansion()
	default:
		return n.Relation, n.Schema == "public" && n.publicScanViolation(generic, subplan, limited)
	}
}

func (n planNode) inspect(name string, generic, subplan, limited bool, hit func(string, planNode)) {
	subplan = subplan || n.Relationship == "SubPlan"
	if relation, offender := n.scanViolation(generic, subplan, limited); offender && !n.coveredRead {
		hit(name+"\t"+n.Kind+"\t"+relation, n)
	}
	for _, kid := range n.Children {
		// A Sort consumes its input. Only a direct LIMIT can stop an index walk.
		kid.inspect(name, generic, subplan, n.Kind == "Limit" && kid.Relationship == "Outer", hit)
	}
}

func planLoops(n float64) *float64 { return &n }

func TestSQLPlanScanPatterns(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	seq := planNode{Kind: "Seq Scan", Schema: "public", Relation: "entity", Loops: planLoops(1)}
	cte := planNode{Kind: "CTE Scan", CTE: "faces", Loops: planLoops(2)}
	array := planNode{Kind: "Function Scan", Function: "unnest", Loops: planLoops(2)}
	index := planNode{Kind: "Index Only Scan", Schema: "public", Relation: "entity", Relationship: "Outer", Loops: planLoops(1)}
	keyed := index
	keyed.IndexCond = "(id = $1)"
	repeated := keyed
	repeated.Loops = planLoops(5)
	filtered := seq
	filtered.Filter = "(id = $1)"
	repeatedScan := filtered
	repeatedScan.Loops = planLoops(2)
	unexecuted := seq
	unexecuted.Loops = planLoops(0)
	requestArray := planNode{Kind: "Function Scan", Function: "unnest", FunctionCall: "unnest($1)", Loops: planLoops(1), Rows: 200}
	repeatedRequest := requestArray
	repeatedRequest.Loops = planLoops(2)
	emptyRequest := repeatedRequest
	emptyRequest.Rows = 0
	declarationArray := emptyRequest
	declarationArray.FunctionCall = "unnest(cfg.read_field_privileges)"

	for _, tc := range []struct {
		name    string
		nodes   []planNode
		generic bool
		want    []string
	}{
		{"one whole scan", []planNode{seq}, false, []string{"Fixture\tSeq Scan\tentity"}},
		{"product relation with post-scan filter", []planNode{filtered}, false, []string{"Fixture\tSeq Scan\tentity"}},
		{"unexecuted sequential scan", []planNode{unexecuted}, false, nil},
		{"generic sequential scan", []planNode{filtered}, true, []string{"Fixture\tSeq Scan\tentity"}},
		{"repeated sequential scan", []planNode{repeatedScan}, false, []string{"Fixture\tSeq Scan\tentity"}},
		{"expand request keys once", []planNode{requestArray}, false, nil},
		{"expand same request keys twice", []planNode{repeatedRequest}, false, []string{"Fixture\tFunction Scan\tunnest"}},
		{"empty bound request array", []planNode{emptyRequest}, false, nil},
		{"stored declaration array", []planNode{declarationArray}, false, []string{"Fixture\tFunction Scan\tunnest"}},
		{"unfiltered rescans", []planNode{cte, array}, false, []string{"Fixture\tCTE Scan\tfaces", "Fixture\tFunction Scan\tunnest"}},
		{"unbounded index walk", []planNode{index}, true, []string{"Fixture\tIndex Only Scan\tentity"}},
		{"keyed or stopped index walk", []planNode{keyed, {Kind: "Limit", Children: []planNode{index}}}, true, nil},
		{"limit after sort", []planNode{{Kind: "Limit", Children: []planNode{{Kind: "Sort", Children: []planNode{index}}}}}, true, []string{"Fixture\tIndex Only Scan\tentity"}},
		{"keyed join", []planNode{repeated}, false, nil},
		{"per-row subquery", []planNode{{Kind: "Limit", Relationship: "SubPlan", Children: []planNode{repeated}}}, false, []string{"Fixture\tIndex Only Scan\tentity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			planNode{Children: tc.nodes}.inspect("Fixture", tc.generic, false, false, func(key string, _ planNode) {
				got = append(got, key)
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

type planNotice struct {
	Query string `json:"Query Text"`
	Plan  planNode
}

type scanIdentity struct{ schema, relation, alias string }

// An index's key columns and the unique keys of its relation: a probe that binds every column of any of them reads at
// most one row, whichever of the relation's equivalent indexes the planner picked.
type indexKeyInfo struct {
	columns []string
	unique  [][]string
}

type indexKeyLookup func(schema, index string) indexKeyInfo

const planIdent = `(?:[a-zA-Z_][a-zA-Z0-9_$]*|"(?:[^"]|"")+")`
const planCast = `::` + planIdent + `(?:\.` + planIdent + `)?(?:\[\])*`
const planNumber = `-?[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?`

// VERBOSE qualifies columns. Consume literals and casts before looking for a
// parameter, InitPlan output, or column of another range-table entry.
var planOperand = regexp.MustCompile(`'(?:[^']|'')*'|` + planCast + `|\(InitPlan [0-9]+\)\.col[0-9]+|\$[1-9][0-9]*|(` + planIdent + `)\.` + planIdent + `|` + planIdent + `|` + planNumber)
var pointLiteral = regexp.MustCompile(`^(?:'(?:[^']|'')*'|` + planNumber + `|true|false)$`)
var pointCast = regexp.MustCompile(`^` + planCast + `$`)

func requestOperand(token []string, alias string) bool {
	qualifier := planIdentifier(token[1])
	return token[0][0] == '$' || token[0][0] == '(' || qualifier != "" && qualifier != alias
}

func hasRequestOperand(cond, alias string) bool {
	return slices.ContainsFunc(planOperand.FindAllStringSubmatch(cond, -1), func(token []string) bool {
		return requestOperand(token, alias)
	})
}

// PostgreSQL parenthesizes its boolean expressions. Split only an outer AND,
// leaving nested expressions and quoted SQL intact.
var planBooleanToken = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|\(|\)| AND | OR `)

func planConjuncts(expr string) []string {
	var terms []string
	depth, start := 0, 1
	for _, token := range planBooleanToken.FindAllStringIndex(expr, -1) {
		switch expr[token[0]:token[1]] {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 && token[1] != len(expr) {
				return []string{expr}
			}
		case " OR ":
			if depth == 1 {
				return []string{expr}
			}
		case " AND ":
			if depth == 1 {
				terms = append(terms, expr[start:token[0]])
				start = token[1]
			}
		}
	}
	if len(terms) == 0 || depth != 0 {
		return []string{expr}
	}
	return append(terms, expr[start:len(expr)-1])
}

// A domain column compared as its base type, (r.role)::authz_relation, is still the indexed column.
var planRelabel = regexp.MustCompile(`^\((` + planIdent + `\.` + planIdent + `)\)` + planCast + `$`)

func indexComparison(term, alias string) (column, operator, value string) {
	left, right, _ := strings.Cut(strings.TrimPrefix(strings.TrimSuffix(term, ")"), "("), " ")
	left = planRelabel.ReplaceAllString(left, "$1")
	name := planOperand.FindStringSubmatch(left)
	if len(name) == 0 || name[0] != left || planIdentifier(name[1]) != alias {
		return "", "", ""
	}
	operator, value, _ = strings.Cut(right, " ")
	return planIdentifier(strings.TrimPrefix(left, name[1]+".")), operator, value
}

// bindsUniqueKeys tells whether equality or ANY binds every index column from the first through the last of a unique
// key's columns: a key column reached past an unbound index column (a PG18 skip scan) walks the whole index.
func (n planNode) bindsUniqueKeys(alias string, columns, keys []string) bool {
	bound := map[string]bool{}
	for _, cond := range planConjuncts(n.IndexCond) {
		column, operator, right := indexComparison(cond, alias)
		if request, constant := pointValue(operator, right, alias); request || constant {
			bound[column] = true
		}
	}
	if end := slices.IndexFunc(columns, func(column string) bool { return !bound[column] }); end >= 0 {
		columns = columns[:end]
	}
	return len(keys) != 0 && !slices.ContainsFunc(keys, func(key string) bool { return !slices.Contains(columns, key) })
}

// pointValue tells whether an equality or ANY binds its column to one request value or one constant.
func pointValue(operator, right, alias string) (request, constant bool) {
	if operator != "=" {
		return false, false
	}
	if array, ok := strings.CutPrefix(right, "ANY ("); ok {
		right = strings.TrimSuffix(array, ")")
	}
	value := planOperand.FindStringSubmatch(right)
	if len(value) == 0 {
		return false, false
	}
	if rest := strings.Trim(strings.Replace(right, value[0], "", 1), "()"); rest != "" && !pointCast.MatchString(rest) {
		return false, false
	}
	return requestOperand(value, alias), pointLiteral.MatchString(value[0])
}

func planIdentifier(ident string) string {
	if quoted, ok := strings.CutPrefix(ident, `"`); ok {
		return strings.ReplaceAll(strings.TrimSuffix(quoted, `"`), `""`, `"`)
	}
	return ident
}

// bindsLeadingRequest walks the index keys in order: constants (equality or IS NULL) may bind a prefix, and the first
// key not bound by a constant must be bound by a request value. Range comparisons bind only a single-key index.
func (n planNode) bindsLeadingRequest(alias string, keys []string) bool {
	for _, key := range keys {
		constant := false
		for _, cond := range planConjuncts(n.IndexCond) {
			column, op, value := indexComparison(cond, alias)
			if column != key {
				continue
			}
			if (op == "=" || len(keys) == 1 && slices.Contains([]string{"<", "<=", ">", ">="}, op)) && hasRequestOperand(value, alias) {
				return true
			}
			_, literal := pointValue(op, value, alias)
			constant = constant || literal || op == "IS" && value == "NULL"
		}
		if !constant {
			return false
		}
	}
	return false
}

// A bounded proof uses a plain B-tree index scan or one bitmap index leaf.
// An unfiltered scan may bind the leading key with request equality or ANY, after a prefix of keys bound to constants.
// Range comparisons still require a single-key index.
// A unique probe may retain a filter when equality or ANY binds the index's columns through every column of a unique
// key, starting at the leading one. All other shapes are offenders by design.
func (n planNode) provesKey(keys indexKeyLookup) bool {
	index := n
	switch n.Kind {
	case "Bitmap Heap Scan":
		index = planNode{}
		for _, child := range n.Children {
			if child.Relationship != "Outer" {
				continue
			}
			if index.Kind != "" || child.Kind != "Bitmap Index Scan" || len(child.Children) != 0 {
				return false
			}
			index = child
		}
	case "Index Scan", "Index Only Scan":
	default:
		return false
	}
	if index.Index == "" || keys == nil {
		return false
	}
	info := keys(n.Schema, index.Index)
	if len(info.columns) == 0 {
		return false
	}
	if n.Filter == "" && index.bindsLeadingRequest(n.Alias, info.columns) {
		return true
	}
	return slices.ContainsFunc(info.unique, func(keys []string) bool { return index.bindsUniqueKeys(n.Alias, info.columns, keys) })
}

func (n planNode) matchingScans(id scanIdentity) []planNode {
	return n.scansWhere(func(scan scanIdentity) bool { return scan == id })
}

func (n planNode) scansWhere(match func(scanIdentity) bool) []planNode {
	var matches []planNode
	// ModifyTable names the target as well as its child scan. Only the child reads it.
	if strings.HasSuffix(n.Kind, " Scan") && match(scanIdentity{n.Schema, n.Relation, n.Alias}) {
		matches = append(matches, n)
	}
	for _, child := range n.Children {
		matches = append(matches, child.scansWhere(match)...)
	}
	return matches
}

// PostgreSQL numbers a repeated alias (s, s_1, s_2, …) in the order of the relations one plan reads, so the executed and
// generic plans of a statement number the same scan differently when only one keeps a trivial subquery scan. The order
// holds: the k-th scan of a relation under one alias base in one plan is the k-th in the other.
func (n planNode) aliasPeers(id scanIdentity) []planNode {
	numbered := func(alias string) (string, int) {
		if i := strings.LastIndexByte(alias, '_'); i > 0 {
			if k, err := strconv.Atoi(alias[i+1:]); err == nil && k > 0 {
				return alias[:i], k
			}
		}
		return alias, 0
	}
	base, _ := numbered(id.alias)
	peers := n.scansWhere(func(scan scanIdentity) bool {
		b, _ := numbered(scan.alias)
		return scan.schema == id.schema && scan.relation == id.relation && b == base
	})
	slices.SortStableFunc(peers, func(a, b planNode) int {
		_, i := numbered(a.Alias)
		_, j := numbered(b.Alias)
		return cmp.Compare(i, j)
	})
	return peers
}

// A single scan, by its place among its alias peers in the executed plan; place -1 when its alias is not unique there.
type singleScan struct {
	scanIdentity
	place, peers int
}

type observedPlan struct {
	singleScans map[singleScan]struct{}
	name        string
	startup     bool
	completeSet bool
	fileTargets bool
	neverRan    map[scanBranch]bool
}

func (p *observedPlan) observeBranches(plan planNode, first bool) {
	if first {
		p.neverRan = map[scanBranch]bool{}
	} else if len(p.neverRan) == 0 {
		return
	}
	visits := map[scanBranch]branchVisit{}
	plan.visits("", visits)
	if first {
		for key, visit := range visits {
			if visit.unique && visit.neverRan {
				p.neverRan[key] = true
			}
		}
		return
	}
	for key := range p.neverRan {
		if visit := visits[key]; !visit.unique || !visit.neverRan {
			delete(p.neverRan, key)
		}
	}
}

type planAudit struct {
	mu        sync.Mutex
	seen      map[string]observedPlan
	offenders map[string]float64
	report    bool
	armed     bool
	received  bool
}

func (a *planAudit) record(key string, loops float64) bool {
	previous, seen := a.offenders[key]
	a.offenders[key] = max(loops, previous)
	return !seen
}

func TestSQLPlanStartupException(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	configScan := planNode{Kind: "Seq Scan", Schema: "public", Relation: "entity_type_config", Loops: planLoops(1), Rows: 25}
	arrayScan := planNode{Kind: "Function Scan", Function: "unnest", Loops: planLoops(2)}
	for _, tc := range []struct {
		name string
		plan planNode
		read string
	}{
		{"LoadMetaDefinitions", configScan, "entity_type_config"},
		{"LoadMetaDefinitions", arrayScan, "unnest"},
		{"LoadRegistryTypeOptions", configScan, "entity_type_config"},
	} {
		t.Run(tc.name+"/"+tc.read, func(t *testing.T) {
			key := tc.name + "\t" + tc.plan.Kind + "\t" + tc.read
			a := planAudit{offenders: map[string]float64{}, seen: map[string]observedPlan{}}
			a.observe(t, tc.name, planNotice{Query: "SELECT 1", Plan: tc.plan}, true)
			a.inspectGeneric(tc.name, a.seen["SELECT 1"], tc.plan, nil)
			require.Empty(t, a.offenders, "registry startup must not need a baseline entry")
			a.inspectGeneric(tc.name, observedPlan{}, tc.plan, nil)
			require.Contains(t, a.offenders, key, "startup observation excused a request scan")
		})
	}
}

func TestSQLPlanDeclaredSetReads(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	types := planNode{Kind: "Seq Scan", Schema: "public", Relation: "entity_type_config", Loops: planLoops(1), Rows: 25}
	hierarchy := planNode{Kind: "Seq Scan", Schema: "public", Relation: "entity_type_allowed_hierarchy", Loops: planLoops(1), Rows: 68}
	genericHierarchy, filteredHierarchy, repeatedHierarchy := hierarchy, hierarchy, hierarchy
	genericHierarchy.Kind = "Index Only Scan"
	filteredHierarchy.Filter = "h.parent_type >= (InitPlan 1).col1"
	repeatedHierarchy.Loops = planLoops(2)
	bitmapHierarchy := hierarchy
	bitmapHierarchy.Kind = "Bitmap Heap Scan"
	bitmapHierarchy.Children = []planNode{{Kind: "Bitmap Index Scan", Index: "entity_type_allowed_hierarchy_pkey"}}
	recheckedHierarchy := bitmapHierarchy
	recheckedHierarchy.RecheckCond = "h.parent_type = 'space'::authz_entity_type"
	engine := planNode{Kind: "Seq Scan", Schema: "public", Relation: "ai_engine", Loops: planLoops(1), Rows: 3}
	targets := planNode{Kind: "Seq Scan", Schema: "public", Relation: "storage_target", Alias: "storage_target",
		Loops: planLoops(1), Rows: 2, Discarded: 1, Filter: "storage_target.enabled"}
	partial := planNode{Kind: "Index Scan", Schema: "public", Relation: "storage_target", Index: "idx_storage_target_enabled"}
	bitmap := planNode{Kind: "Bitmap Heap Scan", Schema: "public", Relation: "storage_target", Alias: "s",
		RecheckCond: "s.enabled", Children: []planNode{{Kind: "Bitmap Index Scan", Index: partial.Index}}}
	walkedTwice, wasteful, wrongIndex := engine, targets, partial
	walkedTwice.Loops = planLoops(2)
	collapsed := planNode{Kind: "Aggregate", Loops: planLoops(1), Rows: 1, Children: []planNode{engine}}
	wasteful.Discarded = 50
	wrongIndex.Index = "storage_target_pkey"
	for _, tc := range []struct {
		name, statement string
		plan            planNode
		generic, want   bool
	}{
		{"complete engine set", "ReadPublicAIEngines", engine, false, true},
		{"complete search type set", "SearchTypeRows", types, false, true},
		{"generic complete search type set", "SearchTypeRows", types, true, true},
		{"complete search hierarchy", "SearchHierarchyRows", hierarchy, false, true},
		{"generic complete search hierarchy", "SearchHierarchyRows", genericHierarchy, true, true},
		{"generic bitmap search hierarchy", "SearchHierarchyRows", bitmapHierarchy, true, true},
		{"partial bitmap search hierarchy", "SearchHierarchyRows", recheckedHierarchy, true, false},
		{"filtered search hierarchy", "SearchHierarchyRows", filteredHierarchy, true, false},
		{"repeated search hierarchy", "SearchHierarchyRows", repeatedHierarchy, false, false},
		{"unnamed type read", "SearchNearby", types, false, false},
		{"complete active target set", "FileStorageTargets", targets, false, true},
		{"enabled target generic index", "FileStorageTargets", partial, true, true},
		{"enabled target generic bitmap", "FileStorageTargets", bitmap, true, true},
		{"whole target generic plan", "FileStorageTargets", wrongIndex, true, false},
		{"unrelated target rows", "FileStorageTargets", wasteful, false, false},
		{"unnamed statement", "GetOneEngine", engine, false, false},
		{"per-row catalogue", "ReadPublicAIEngines", walkedTwice, false, false},
		{"collapsed catalogue", "ReadPublicAIEngines", collapsed, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.plan.returnsDeclaredSet(tc.statement, tc.generic); got != tc.want {
				t.Fatalf("complete declared set = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSQLPlanCompleteEngineCatalogueOverPostgres(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	pool := testkit.RegistryDatabase(t)
	if _, err := sqlc.New(pool).ReadPublicAIEngines(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func registryPlanCaller(name string) bool {
	switch name {
	case "LoadRegistryAttributeTypes", "LoadRegistryDirectReadRule", "LoadRegistryTypeOptions",
		"LoadRegistryOutboxKinds", "LoadRegistryFileStagingGrace", "LoadFileProcessingPolicy", "LoadMetaDefinitions", "EnabledVCSubjects":
	default:
		return false
	}
	var callers [32]uintptr
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers[:])])
	for frame, more := frames.Next(); ; frame, more = frames.Next() {
		if frame.Function == "github.com/alkem-io/server-go/internal/adapter/postgres.loadRegistry" {
			return true
		}
		if !more {
			return false
		}
	}
}

// For inline SQL the notice arrives while pgx is still called by its consumer.
func productPlanCaller() bool {
	const module = "github.com/alkem-io/server-go/"
	var callers [32]uintptr
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers[:])])
	for frame, more := frames.Next(); ; frame, more = frames.Next() {
		// PostgreSQL emits deferred constraint plans while pgx commits.
		if frame.Function == "github.com/jackc/pgx/v5.(*dbTx).Commit" {
			return false
		}
		if path, ok := strings.CutPrefix(frame.Function, module); ok {
			file := filepath.Base(frame.File)
			if strings.HasPrefix(path, "internal/adapter/postgres/scope.") {
				switch file {
				case "view.go", "transaction.go", "pool_queries.go", "one_read.go", "operation_read.go":
					continue
				}
			}
			if file != "sql_plan_guard_test.go" {
				// Generated queries carry a name. Raw notices here come from SQL inside PostgreSQL.
				return !strings.HasSuffix(file, "_test.go") && !strings.HasPrefix(path, "internal/testkit.") &&
					!strings.HasPrefix(path, "internal/adapter/postgres/sqlc.") && !strings.HasPrefix(path, "migrations.")
			}
		}
		if !more {
			return false
		}
	}
}

func (a *planAudit) accept(t *testing.T, notice *pgconn.Notice) {
	header, body, ok := strings.Cut(notice.Message, "\n")
	if !ok || !strings.HasSuffix(header, "plan:") {
		return
	}
	var p planNotice
	if json.Unmarshal([]byte(body), &p) != nil || p.Query == "" {
		t.Error("sql-plan: could not decode actual plan")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.received = true
	name := pgscope.StatementName(p.Query)
	if name == "raw SQL" {
		words := strings.Fields(p.Query)
		if len(words) == 0 || !slices.Contains([]string{"SELECT", "INSERT", "UPDATE", "DELETE", "WITH", "MERGE", "VALUES", "TABLE"}, strings.ToUpper(words[0])) {
			return
		}
		if strings.Contains(notice.Where, "PL/pgSQL function ") || !productPlanCaller() {
			return
		}
		name = fmt.Sprintf("raw-%x", sha256.Sum256([]byte(p.Query)))[:20]
	}
	a.observe(t, name, p, registryPlanCaller(name))
}

func (a *planAudit) observe(t *testing.T, name string, p planNotice, startup bool) {
	observed, seen := a.seen[p.Query]
	observed.observeBranches(p.Plan, !seen)
	observed.name = name
	observed.startup = startup && (!seen || observed.startup)
	complete := p.Plan.returnsDeclaredSet(name, false)
	observed.completeSet = complete && (!seen || observed.completeSet)
	var fileScope string
	if name == "PrepareFileBlob" {
		fileScope = p.Plan.fileTargetScope(false)
	}
	observed.fileTargets = fileScope != "" && (!seen || observed.fileTargets)
	if !startup && !complete {
		if fileScope != "" {
			p.Plan.markCoveredReads("", fileScope, nil, nil)
		}
		a.inspectActual(t.Errorf, name, p.Plan, &observed)
	}
	a.seen[p.Query] = observed
}

func (a *planAudit) inspectActual(report func(string, ...any), name string, plan planNode, observed *observedPlan) {
	plan.inspect(name, false, false, false, func(key string, scan planNode) {
		// PostgreSQL may prefer scanning a small table once. The generic
		// plan must prove an index on the requested key for the same scan.
		if scan.Kind == "Seq Scan" && scan.loops() == 1 && scan.Alias != "" {
			if observed.singleScans == nil {
				observed.singleScans = map[singleScan]struct{}{}
			}
			id := scanIdentity{scan.Schema, scan.Relation, scan.Alias}
			peers := plan.aliasPeers(id)
			place := slices.IndexFunc(peers, func(peer planNode) bool { return peer.Alias == scan.Alias })
			if slices.ContainsFunc(peers[place+1:], func(peer planNode) bool { return peer.Alias == scan.Alias }) {
				place = -1
			}
			observed.singleScans[singleScan{id, place, len(peers)}] = struct{}{}
			return
		}
		if a.record(key, scan.loops()) {
			report("sql-plan offender\t%s\t%.0f", key, scan.loops())
		}
	})
}

func (a *planAudit) install() {
	// auto_explain observes the real binds and the execution that already happened.
	settings := map[string]string{"session_preload_libraries": "auto_explain", "auto_explain.log_min_duration": "0",
		"auto_explain.log_analyze": "on", "auto_explain.log_timing": "off", "auto_explain.log_verbose": "on", "auto_explain.log_format": "json",
		"auto_explain.log_level": "notice", "auto_explain.log_parameter_max_length": "0"}
	testkit.TestDatabaseSetup = func(ctx context.Context, admin *pgx.Conn, quoted string) error {
		var sql strings.Builder
		for k, v := range settings {
			fmt.Fprintf(&sql, "ALTER DATABASE %s SET %s TO '%s';", quoted, k, v)
		}
		_, err := admin.PgConn().Exec(ctx, sql.String()).ReadAll()
		return err
	}
	testkit.TestPoolProbe = func(t *testing.T, cfg *pgxpool.Config, private bool) {
		a.mu.Lock()
		a.armed = true
		a.mu.Unlock()
		if !private {
			for k, v := range settings {
				cfg.ConnConfig.RuntimeParams[k] = v
			}
		}
		old := cfg.ConnConfig.OnNotice
		cfg.ConnConfig.OnNotice = func(c *pgconn.PgConn, n *pgconn.Notice) {
			if old != nil {
				old(c, n)
			}
			a.accept(t, n)
		}
	}
}

func (a *planAudit) generic(cfg *pgx.ConnConfig) int {
	ctx := context.Background()
	cfg.ConnectTimeout = 10 * time.Second
	cfg.RuntimeParams["enable_seqscan"] = "off"
	cfg.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	cfg.RuntimeParams["jit"] = "off"
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.RuntimeParams["statement_timeout"] = "15000"
	cfg.RuntimeParams["application_name"] = "sql-plan-guard-generic"
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		fmt.Println("sql-plan cannot open generic planning connection")
		return 1
	}
	defer func() { _ = c.Close(ctx) }()
	// A migration that builds an index on a non-empty table stamps its size into pg_class; the guard assumes unknown
	// statistics (generic plans over never-analyzed tables), so it clears every size no ANALYZE or VACUUM wrote.
	if err := pgx.BeginTxFunc(ctx, c, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		return testkit.ClearStampedStats(ctx, tx)
	}); err != nil {
		fmt.Println("sql-plan cannot clear the table sizes migration index builds stamped")
		return 1
	}
	// PostgreSQL can evaluate a stable bound-identity expression while planning.
	if _, err := c.Exec(ctx, `SELECT set_config('app.requester',id::text,false),set_config('app.actor',id::text,false)
	 FROM public.entity WHERE entity_type='anonymous'`); err != nil {
		fmt.Println("sql-plan cannot bind the seeded visitor for generic planning")
		return 1
	}
	return a.inspectGenericQueries(func(query string) (planNode, error) {
		return explainGeneric(ctx, c, query)
	}, catalogIndexKeys(ctx, c))
}

// writeStatements writes the product statements the guard audited, by name, as JSON: the input of the plan audit on
// acceptance statistics (#62), which plans them where the tables have their real sizes. Startup reads, complete-set reads
// and the tests' own SQL are left out.
func (a *planAudit) writeStatements(path string) error {
	type statement struct{ Name, Query string }
	statements := []statement{}
	for query, observed := range a.seen {
		if !observed.startup && !observed.completeSet && !strings.HasPrefix(observed.name, "raw-") {
			statements = append(statements, statement{observed.name, query})
		}
	}
	slices.SortFunc(statements, func(x, y statement) int { return cmp.Or(cmp.Compare(x.Name, y.Name), cmp.Compare(x.Query, y.Query)) })
	data, err := json.MarshalIndent(statements, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600) //nolint:gosec // the operator running the audit names its output file
}

func explainGeneric(ctx context.Context, c *pgx.Conn, query string) (planNode, error) {
	stmt := "EXPLAIN (GENERIC_PLAN, VERBOSE, COSTS OFF, FORMAT JSON) " + query
	// Parse one command, then send it without binding the enclosed query.
	if _, err := c.Prepare(ctx, "", stmt); err != nil {
		return planNode{}, err
	}
	results, err := c.PgConn().Exec(ctx, stmt).ReadAll()
	var plans []planNotice
	if err == nil && len(results) == 1 && len(results[0].Rows) == 1 {
		err = json.Unmarshal(results[0].Rows[0][0], &plans)
	}
	if err == nil && len(plans) == 1 {
		return plans[0].Plan, nil
	}
	return planNode{}, err
}

func catalogIndexKeys(ctx context.Context, c *pgx.Conn) indexKeyLookup {
	cache := map[[2]string]indexKeyInfo{}
	return func(schema, index string) indexKeyInfo {
		key := [2]string{schema, index}
		if info, ok := cache[key]; ok {
			return info
		}
		var info indexKeyInfo
		var unique []string
		// An expression key column has no name, so no condition binds it.
		err := c.QueryRow(ctx, `WITH keys AS (SELECT i.indexrelid,i.indrelid,i.indisunique AND i.indpred IS NULL AND i.indisvalid AS unique,
  ARRAY(SELECT COALESCE(a.attname::text,'') FROM unnest(i.indkey) WITH ORDINALITY AS k(num,ord)
   LEFT JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.num WHERE k.ord<=i.indnkeyatts ORDER BY k.ord) AS columns
 FROM pg_index i JOIN pg_class x ON x.oid=i.indexrelid JOIN pg_am am ON am.oid=x.relam WHERE am.amname='btree')
 SELECT k.columns,ARRAY(SELECT array_to_string(u.columns,',') FROM keys u WHERE u.indrelid=k.indrelid AND u.unique)
 FROM keys k JOIN pg_index i ON i.indexrelid=k.indexrelid JOIN pg_class x ON x.oid=k.indexrelid JOIN pg_namespace n ON n.oid=x.relnamespace
 WHERE (n.nspname=$1 OR ($1='pg_temp' AND n.oid=pg_my_temp_schema())) AND x.relname=$2 AND i.indisvalid`, schema, index).Scan(&info.columns, &unique)
		for _, key := range unique {
			info.unique = append(info.unique, strings.Split(key, ","))
		}
		if err != nil {
			info = indexKeyInfo{}
		}
		cache[key] = info
		return info
	}
}

func (a *planAudit) inspectGenericQueries(explain func(string) (planNode, error), keys indexKeyLookup) int {
	gaps := 0
	for query, observed := range a.seen {
		plan, err := explain(query)
		if err == nil && plan.Kind != "" {
			a.proveGenericReads(observed.name, observed, &plan)
			a.inspectGeneric(observed.name, observed, plan, keys)
			continue
		}
		code := fmt.Sprintf("%T", err)
		var p *pgconn.PgError
		if errors.As(err, &p) {
			code = p.Code
		}
		gaps++
		fmt.Printf("sql-plan gap %s %s\n", observed.name, code)
	}
	fmt.Printf("sql-plan statements=%d offenders=%d rejected=%d generic-gaps=%d\n", len(a.seen), len(a.offenders), len(a.offenders), gaps)
	return gaps
}

func (a *planAudit) inspectGeneric(name string, observed observedPlan, plan planNode, keys indexKeyLookup) {
	if observed.startup {
		return
	}
	if observed.completeSet {
		if !plan.returnsDeclaredSet(name, true) {
			a.record(name+"\tDeclared Set Without Proof\t"+completeSetReads[name], 1)
		}
		return
	}
	plan.inspect(name, true, false, false, func(key string, scan planNode) {
		a.record(key, scan.loops())
	})
	for single := range observed.singleScans {
		key := name + "\tSeq Scan\t" + single.relation
		peers := plan.aliasPeers(single.scanIdentity)
		if single.place < 0 || len(peers) != single.peers || !peers[single.place].provesKey(keys) {
			a.record(key, 1)
		} else if a.report {
			fmt.Printf("sql-plan accepted\tsingle scan with generic key\t%s\t1\n", key)
		}
	}
}

func (a *planAudit) proveGenericReads(name string, observed observedPlan, plan *planNode) {
	var fileScope string
	if observed.fileTargets {
		fileScope = plan.fileTargetScope(true)
		if fileScope == "" {
			a.record(name+"\tDeclared Set Without Proof\tstorage_target", 1)
		}
	}
	if fileScope == "" && len(observed.neverRan) == 0 {
		return
	}
	visits := map[scanBranch]branchVisit{}
	plan.visits("", visits)
	plan.markCoveredReads("", fileScope, observed.neverRan, visits)
}

func (n *planNode) markCoveredReads(scope, fileScope string, neverRan map[scanBranch]bool, generic map[scanBranch]branchVisit) {
	if n.Subplan != "" {
		scope = n.Subplan
	}
	n.coveredRead = fileScope != "" && scope == fileScope && n.Relation == "storage_target" ||
		n.unexecutedIndex(scope, neverRan, generic)
	for i := range n.Children {
		n.Children[i].markCoveredReads(scope, fileScope, neverRan, generic)
	}
}

func (n planNode) unexecutedIndex(scope string, neverRan map[scanBranch]bool, generic map[scanBranch]branchVisit) bool {
	switch n.Kind {
	case "Index Scan", "Index Only Scan":
		key, ok := n.branch(scope)
		return ok && neverRan[key] && generic[key].unique
	default:
		return false
	}
}

func TestSQLPlanFileTargetArrayProof(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	target := planNode{Kind: "Index Only Scan", Schema: "public", Relation: "storage_target",
		Index: "idx_storage_target_enabled", Subplan: "InitPlan 1", Relationship: "InitPlan",
		Loops: planLoops(1), Rows: 2}
	root := planNode{Loops: planLoops(1), Rows: 1, Output: []string{"p.name", "t.names"}, Children: []planNode{
		{Kind: "Result", Subplan: "CTE targets", Output: []string{"(InitPlan 1).col1"}, Children: []planNode{target}},
		{Kind: "CTE Scan", CTE: "targets", Alias: "t", Loops: planLoops(1), Rows: 1},
	}}
	if got := root.fileTargetScope(false); got != target.Subplan {
		t.Fatalf("complete file targets scope = %q", got)
	}
	root.Output = []string{"p.name"}
	if got := root.fileTargetScope(false); got != "" {
		t.Fatal("an internal target list is not the returned declaration set")
	}
	root.Output = []string{"p.name", "t.names"}
	root.Children[0].Children[0].Discarded = 50
	if got := root.fileTargetScope(false); got != "" {
		t.Fatal("the target scan reads unrelated rows")
	}
}

func TestSQLPlanGenericIndexNeedsExecutedPlanEvidence(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	actual := planNode{Kind: "Seq Scan", Schema: "public", Alias: "p", Relation: "profile", Filter: "p.visible", Loops: planLoops(0)}
	index := actual
	index.Kind, index.Loops = "Index Scan", nil
	active, unknown, otherAlias, otherScope, otherFilter := actual, actual, actual, actual, actual
	active.Loops = planLoops(1)
	unknown.Loops = nil
	otherAlias.Alias = "other"
	otherScope.Subplan = "CTE extra"
	otherFilter.Filter = "p.hidden"
	for _, tc := range []struct {
		name      string
		executed  []planNode
		generic   planNode
		wantBlock bool
	}{
		{"seen idle in every execution", []planNode{actual, actual}, index, false},
		{"seen executing later", []planNode{actual, active}, index, true},
		{"missing from another execution", []planNode{actual, {}}, index, true},
		{"no actual loop counter", []planNode{unknown}, index, true},
		{"different alias", []planNode{otherAlias}, index, true},
		{"different plan scope", []planNode{otherScope}, index, true},
		{"different scan filter", []planNode{otherFilter}, index, true},
		{"ambiguous actual branches", []planNode{{Children: []planNode{actual, actual}}}, index, true},
		{"ambiguous generic branches", []planNode{actual}, planNode{Children: []planNode{index, index}}, true},
		{"generic sequential scan still blocks", []planNode{actual}, unknown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed observedPlan
			for i, plan := range tc.executed {
				observed.observeBranches(plan, i == 0)
			}
			a := planAudit{offenders: map[string]float64{}}
			plan := tc.generic
			a.proveGenericReads("Fixture", observed, &plan)
			a.inspectGeneric("Fixture", observed, plan, nil)
			if blocked := len(a.offenders) != 0; blocked != tc.wantBlock {
				t.Fatalf("offenders %v, want blocked=%t", a.offenders, tc.wantBlock)
			}
		})
	}
}

func TestSQLPlanUnexecutedIndexOverPostgres(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	pool := testkit.RegistryDatabase(t)
	rows, err := pool.Query(t.Context(), `-- name: FixtureUnexecutedIndex :many
 SELECT name FROM ai_engine WHERE $1::boolean ORDER BY name`, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("the disabled branch returned an engine")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLPlanStructuralKeyProof(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	const tenant = "(w.tenant_id = $1)"
	const event = "(w.event_name = $2)"
	keyed := planNode{Kind: "Index Scan", Schema: "public", Relation: "widget", Alias: "w", Index: "widgets_tenant", IndexCond: tenant}
	write := planNode{Kind: "ModifyTable", Schema: keyed.Schema, Relation: keyed.Relation, Alias: keyed.Alias, Children: []planNode{keyed}}
	residual, composite, unique, array, broad, constant, outer := keyed, keyed, keyed, keyed, keyed, keyed, keyed
	residual.Filter = event
	composite.Index, composite.IndexCond = "widgets_tenant_event", "("+tenant+" AND "+event+")"
	leading, leadingSet, trailing, compositeRange := composite, composite, composite, composite
	leading.IndexCond, leadingSet.IndexCond = tenant, "(w.tenant_id = ANY ($1))"
	leadingResidual := leading
	leadingResidual.Filter = event
	// A constant-bound prefix (credential_allowed_role's resource type and null resource) before the requested key.
	constantPrefix := keyed
	constantPrefix.Index, constantPrefix.IndexCond = "widgets_kind_parent_tenant", "((w.kind = 'board'::text) AND (w.parent_id IS NULL) AND "+tenant+")"
	constantOnly, constantResidual, constantGap := constantPrefix, constantPrefix, constantPrefix
	constantOnly.IndexCond = "((w.kind = 'board'::text) AND (w.parent_id IS NULL))"
	constantResidual.Filter = event
	constantGap.IndexCond = "((w.kind = 'board'::text) AND " + tenant + ")"
	// fact_type's (fact_id, entity_type, value_kind) unique index probed by its primary key's (fact_id, entity_type).
	peerUnique := keyed
	peerUnique.Index, peerUnique.IndexCond, peerUnique.Filter = "widgets_tenant_event_kind", "("+tenant+" AND "+event+")", "(w.active = true)"
	peerPartial := peerUnique
	peerPartial.IndexCond = tenant
	relabeled := constantPrefix
	relabeled.IndexCond = "((w.kind = 'board'::text) AND (w.parent_id IS NULL) AND ((w.tenant_id)::tenant_key = (InitPlan 2).col1))"
	trailing.IndexCond = event
	compositeRange.IndexCond = "((w.tenant_id >= $1) AND " + event + ")"
	unique.Index, unique.IndexCond, unique.Filter = "widgets_pkey", "(w.id = $1)", event
	// The relation's unique id reached through an index led by an unbound column: a skip scan over the whole index.
	skipped := unique
	skipped.Index = "widgets_created_id"
	array.Index, array.IndexCond, array.Filter = "widgets_pkey", "(w.id = ANY ((InitPlan 1).col1))", event
	broad.IndexCond, broad.Filter = "(w.tenant_id = ANY ($1))", event
	constant.IndexCond = "(w.tenant_id = 1)"
	outer.IndexCond = "(w.tenant_id = candidate.id)"
	audit := planNode{Kind: "Index Scan", Schema: "public", Relation: "entity_type_config", Alias: "entity_type_config", Index: "entity_type_config_pkey",
		IndexCond: "(entity_type_config.entity_type = 'platform'::authz_entity_type)"}
	leaf, bare := planNode{Kind: "Bitmap Index Scan", Index: keyed.Index, IndexCond: tenant}, planNode{Kind: "Bitmap Index Scan", Index: keyed.Index}
	bitmap := planNode{Kind: "Bitmap Heap Scan", Schema: keyed.Schema, Relation: keyed.Relation, Alias: keyed.Alias,
		Children: []planNode{{Kind: "Result", Relationship: "InitPlan"}, {Kind: "BitmapOr", Relationship: "Outer", Children: []planNode{leaf, bare}}}}
	and := bitmap
	and.Children = slices.Clone(bitmap.Children)
	and.Children[1].Kind = "BitmapAnd"
	and.Children[1].Children = []planNode{leaf, {Kind: "Bitmap Index Scan", Index: "widgets_active", IndexCond: "(w.active = true)"}}
	or := bitmap
	or.Children = []planNode{{Kind: "BitmapOr", Relationship: "Outer", Children: []planNode{leaf, and.Children[1]}}}
	allOr := bitmap
	allOr.Children = []planNode{{Kind: "BitmapOr", Relationship: "Outer", Children: []planNode{leaf, leaf}}}
	leaf.Relationship = "Outer"
	single := bitmap
	single.Children = []planNode{leaf}
	getPlans := planNode{Kind: "Index Scan", Schema: "public", Relation: "license_plan", Alias: "lp", Index: "idx_license_plan_scope",
		IndexCond: "((lp.scope >= COALESCE($1, enum_first(NULL::authz_entity_type))) AND (lp.scope <= COALESCE($1, enum_last(NULL::authz_entity_type))))"}
	activity := audit
	activity.Kind, activity.Alias, activity.Index, activity.IndexCond, activity.Filter = "Bitmap Heap Scan", "c", "", "", "c.is_actor"
	activity.Children = []planNode{{Kind: "Bitmap Index Scan", Relationship: "Outer", Index: audit.Index, IndexCond: "(c.entity_type = ANY ((InitPlan 7).col1))"}}
	conversation := activity
	conversation.Alias, conversation.Filter = audit.Alias, "entity_type_config.is_actor"
	conversation.Children = []planNode{{Kind: "Result", Relationship: "InitPlan"}, {Kind: "Bitmap Index Scan", Relationship: "Outer", Index: audit.Index,
		IndexCond: "(entity_type_config.entity_type = ANY ((InitPlan 3).col1))"}}
	keys := func(_, index string) indexKeyInfo {
		switch index {
		case "widgets_pkey":
			return indexKeyInfo{columns: []string{"id"}, unique: [][]string{{"id"}}}
		case "entity_type_config_pkey":
			return indexKeyInfo{columns: []string{"entity_type"}, unique: [][]string{{"entity_type"}}}
		case "idx_license_plan_scope":
			return indexKeyInfo{columns: []string{"scope"}}
		case "widgets_tenant":
			return indexKeyInfo{columns: []string{"tenant_id"}}
		case "widgets_tenant_event":
			return indexKeyInfo{columns: []string{"tenant_id", "event_name"}, unique: [][]string{{"tenant_id", "event_name"}}}
		case "widgets_kind_parent_tenant":
			return indexKeyInfo{columns: []string{"kind", "parent_id", "tenant_id"}}
		case "widgets_created_id":
			return indexKeyInfo{columns: []string{"created_at", "id"}, unique: [][]string{{"id"}}}
		case "widgets_tenant_event_kind":
			return indexKeyInfo{columns: []string{"tenant_id", "event_name", "kind"}, unique: [][]string{{"tenant_id", "event_name", "kind"}, {"tenant_id", "event_name"}}}
		}
		return indexKeyInfo{}
	}
	for _, tc := range []struct {
		name string
		plan planNode
		want bool
	}{
		{"tenant index leaves event in filter", residual, false}, {"composite lookup", composite, true},
		{"unique equality", unique, true}, {"unique set", array, true}, {"nonunique set with residual", broad, false},
		{"constant-only nonunique", constant, false}, {"audit singleton literal", audit, true}, {"outer value", outer, true},
		{"some OR leaves keyed", bitmap, false}, {"nested OR leaf unkeyed", or, false}, {"all OR leaves keyed", allOr, false},
		{"AND with unbounded sibling", and, false}, {"single keyed bitmap leaf", single, true}, {"trailing composite key only", trailing, false},
		{"leading composite equality", leading, true}, {"leading composite set", leadingSet, true},
		{"leading composite key with residual filter", leadingResidual, false},
		{"constant prefix then requested key", constantPrefix, true}, {"constant prefix only", constantOnly, false},
		{"constant prefix with residual filter", constantResidual, false}, {"requested key after an unbound key", constantGap, false},
		{"domain key compared as its base type", relabeled, true},
		{"relation's unique key bound through a wider index", peerUnique, true}, {"part of the relation's unique key", peerPartial, false},
		{"relation's unique key after an unbound leading column", skipped, false},
		{"composite range with trailing equality", compositeRange, false},
		{"GetPlans scope range", getPlans, true}, {"CheckConversationCreation bitmap", conversation, true}, {"MaterializeActivity bitmap", activity, true},
		{"write with one keyed scan", write, true},
		{"ambiguous scan identity", planNode{Children: []planNode{keyed, keyed}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const name = "Fixture"
			seq := planNode{Kind: "Seq Scan", Schema: keyed.Schema, Relation: keyed.Relation, Alias: keyed.Alias, Loops: planLoops(1), Discarded: 10000}
			if tc.plan.Relation != "" {
				seq.Relation, seq.Alias = tc.plan.Relation, tc.plan.Alias
			}
			audit := planAudit{offenders: map[string]float64{}}
			var observed observedPlan
			audit.inspectActual(t.Errorf, name, seq, &observed)
			audit.inspectGeneric(name, observed, tc.plan, keys)
			if got := len(audit.offenders) == 0; got != tc.want {
				t.Fatalf("key proof = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSQLPlanSingleScanRequiresGenericPlanOfItsQuery(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	const name = "raw-fixture"
	const first = "SELECT w.id FROM widget w WHERE w.id = $1 AND w.kind = 1"
	const second = "SELECT w.id FROM widget w WHERE w.id = $1 AND w.kind = 2"
	seq := planNode{Kind: "Seq Scan", Schema: "public", Relation: "widget", Alias: "w",
		Filter: "(w.id = 14)", Loops: planLoops(1), Rows: 1, Discarded: 20}
	index := planNode{Kind: "Index Scan", Schema: seq.Schema, Relation: seq.Relation,
		Alias: seq.Alias, Index: "widget_pkey", IndexCond: "(w.id = $1)"}
	audit := planAudit{offenders: map[string]float64{}, seen: map[string]observedPlan{}}
	audit.observe(t, name, planNotice{Query: first, Plan: seq}, false)
	audit.observe(t, name, planNotice{Query: second, Plan: seq}, false)

	calls := map[string]int{}
	gaps := audit.inspectGenericQueries(func(query string) (planNode, error) {
		calls[query]++
		if query == second {
			return index, nil
		}
		return planNode{Kind: "Result"}, nil
	}, func(_, _ string) indexKeyInfo { return indexKeyInfo{columns: []string{"id"}} })
	require.Zero(t, gaps)
	require.Equal(t, map[string]int{first: 1, second: 1}, calls)
	require.Equal(t, map[string]float64{name + "\tSeq Scan\twidget": 1}, audit.offenders)
}

func TestSQLPlanSingleScanMatchesRenumberedAliases(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	// The executed plan kept a trivial subquery scan s that the generic plan dropped, so its later s aliases run one ahead.
	// Its first widget scan walks a range under a LIMIT, which proves no key and is no single scan.
	walk := planNode{Kind: "Index Scan", Schema: "public", Relation: "widget", Alias: "s_14", Index: "widget_created_id", IndexCond: "(s_14.created_at < $2)"}
	executed := planNode{Kind: "Append", Children: []planNode{
		{Kind: "Subquery Scan", Alias: "s", Loops: planLoops(1)},
		{Kind: "Limit", Children: []planNode{walk}},
		{Kind: "Seq Scan", Schema: "public", Relation: "widget", Alias: "s_16", Filter: "(s_16.id = ANY ((InitPlan 1).col1))", Loops: planLoops(1)},
		{Kind: "Seq Scan", Schema: "public", Relation: "widget", Alias: "s_19", Filter: "(s_19.id = ANY ((InitPlan 2).col1))", Loops: planLoops(1)},
	}}
	genericWalk := walk
	genericWalk.Alias, genericWalk.IndexCond = "s_13", "(s_13.created_at < $2)"
	first := planNode{Kind: "Index Scan", Schema: "public", Relation: "widget", Alias: "s_15", Index: "widget_pkey", IndexCond: "(s_15.id = ANY ((InitPlan 1).col1))"}
	second, unkeyed := first, first
	second.Alias, second.IndexCond = "s_18", "(s_18.id = ANY ((InitPlan 2).col1))"
	unkeyed.Alias, unkeyed.IndexCond = "s_18", ""
	keys := func(_, index string) indexKeyInfo {
		switch index {
		case "widget_pkey":
			return indexKeyInfo{columns: []string{"id"}, unique: [][]string{{"id"}}}
		case "widget_created_id": // a range on a composite index's leading key proves no key
			return indexKeyInfo{columns: []string{"created_at", "id"}}
		}
		return indexKeyInfo{}
	}
	misplaced := genericWalk
	misplaced.Alias, misplaced.IndexCond = "s_16", "(s_16.created_at < $2)"
	limited := func(scan planNode) planNode { return planNode{Kind: "Limit", Children: []planNode{scan}} }
	for _, tc := range []struct {
		name    string
		generic []planNode
		want    bool
	}{
		{"each renumbered scan keyed beside a range walk", []planNode{limited(genericWalk), first, second}, true},
		{"a renumbered scan unkeyed", []planNode{limited(genericWalk), first, unkeyed}, false},
		{"a renumbered scan missing", []planNode{limited(genericWalk), first}, false},
		{"the range walk numbered in a single scan's place", []planNode{first, limited(misplaced), second}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audit := planAudit{offenders: map[string]float64{}}
			var observed observedPlan
			audit.inspectActual(t.Errorf, "Fixture", executed, &observed)
			audit.inspectGeneric("Fixture", observed, planNode{Kind: "Append", Children: tc.generic}, keys)
			if got := len(audit.offenders) == 0; got != tc.want {
				t.Fatalf("key proof = %t, want %t: %v", got, tc.want, audit.offenders)
			}
		})
	}
}

func TestSQLPlanStructuralKeyOverPostgres(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	ctx := t.Context()
	c, err := testkit.RegistryDatabase(t).Acquire(ctx)
	require.NoError(t, err)
	defer c.Release()
	_, err = c.Exec(ctx, `CREATE TEMP TABLE guard_key_fixture (id integer PRIMARY KEY, tenant integer, event integer);
 INSERT INTO guard_key_fixture SELECT n, 1, n FROM generate_series(1,10001) n;
 CREATE INDEX ON guard_key_fixture (tenant);
 ANALYZE guard_key_fixture; SET enable_seqscan=off`)
	require.NoError(t, err)
	keys := catalogIndexKeys(ctx, c.Conn())
	const query = `SELECT * FROM guard_key_fixture w WHERE tenant=$1 AND event=$2`
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{query, false}, {`SELECT * FROM guard_key_fixture w WHERE id=$1 AND event=$2`, true},
		{`SELECT * FROM guard_key_fixture w WHERE id=ANY($1) AND event=$2`, true},
	} {
		plan, err := explainGeneric(ctx, c.Conn(), tc.query)
		require.NoError(t, err)
		require.Equal(t, tc.want, plan.provesKey(keys), "%s: index=%q filter=%q", tc.query, plan.Index, plan.Filter)
	}
	_, err = c.Exec(ctx, `DROP INDEX guard_key_fixture_tenant_idx; CREATE UNIQUE INDEX ON guard_key_fixture (tenant,event)`)
	require.NoError(t, err)
	plan, err := explainGeneric(ctx, c.Conn(), query)
	require.NoError(t, err)
	require.True(t, plan.provesKey(keys))
	plan, err = explainGeneric(ctx, c.Conn(), `SELECT * FROM guard_key_fixture w WHERE tenant=ANY($1)`)
	require.NoError(t, err)
	require.True(t, plan.provesKey(keys))
	// A wider index knows its relation's unique keys, so binding the primary key through it is a unique probe.
	_, err = c.Exec(ctx, `CREATE INDEX guard_key_fixture_wide ON guard_key_fixture (id,tenant) WHERE event>0`)
	require.NoError(t, err)
	wide := catalogIndexKeys(ctx, c.Conn())("pg_temp", "guard_key_fixture_wide")
	require.Equal(t, []string{"id", "tenant"}, wide.columns)
	require.ElementsMatch(t, [][]string{{"id"}, {"tenant", "event"}}, wide.unique, "the partial index itself is no unique key")
}

func TestSQLPlanGenericGapFailsAudit(t *testing.T) {
	// Serial: it exercises the package-wide SQL plan audit.
	cfg := testkit.RegistryDatabase(t).Config().ConnConfig.Copy()
	a := planAudit{offenders: map[string]float64{}, seen: map[string]observedPlan{
		"SELECT id FROM public.entity WHERE id=$1":                 {name: "FixtureKeyedQuery"},
		"SELECT id FROM public.entity WHERE id=$1 AND $2 IS NULL":  {name: "FixturePlanGap"},
		"SELECT id FROM public.entity WHERE id=$1 AND $2 IS NULL ": {name: "LoadRegistryAttributeTypes", startup: true},
	}}
	if gaps := a.generic(cfg); gaps != 2 {
		t.Fatalf("generic planning failures = %d, want 2", gaps)
	}
}

func TestMain(m *testing.M) {
	if config.IntegrationDatabaseURL() == "" {
		os.Exit(m.Run())
	}
	cfg, err := pgx.ParseConfig(config.IntegrationDatabaseURL())
	if err != nil {
		fmt.Println("sql-plan invalid integration database configuration")
		os.Exit(1)
	}
	// The generic plans are built on the integration database, so it gets the catalogue statistics the template carries.
	analyze, err := pgx.ConnectConfig(context.Background(), cfg.Copy())
	if err == nil {
		err = errors.Join(testkit.AnalyzeCatalogue(context.Background(), analyze), analyze.Close(context.Background()))
	}
	if err != nil {
		fmt.Println("sql-plan cannot analyze the integration database's catalogue:", err)
		os.Exit(1)
	}
	a := planAudit{
		seen: map[string]observedPlan{}, offenders: map[string]float64{},
		report: config.IntegrationPlanGuardReport(),
	}
	a.install()
	rc := m.Run()
	a.mu.Lock()
	if !a.armed {
		a.mu.Unlock()
		os.Exit(rc)
	}
	if !a.received {
		fmt.Println("sql-plan no executed plans were captured")
		rc = 1
	}
	if len(a.seen) != 0 && a.generic(cfg) != 0 {
		rc = 1
	}
	if path := config.IntegrationPlanGuardStatements(); path != "" {
		if err := a.writeStatements(path); err != nil {
			fmt.Println("sql-plan cannot write the audited statements:", err)
			rc = 1
		}
	}
	lines := make([]string, 0, len(a.offenders))
	for key, loops := range a.offenders {
		lines = append(lines, fmt.Sprintf("%s\t%.0f", key, loops))
	}
	if len(lines) > 0 {
		rc = 1
	}
	slices.Sort(lines)
	for _, line := range lines {
		fmt.Printf("sql-plan offender\t%s\n", line)
	}
	a.mu.Unlock()
	os.Exit(rc)
}
