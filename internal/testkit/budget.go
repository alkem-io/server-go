// Package testkit holds helpers shared by integration tests. It is imported
// only from *_test.go files.
package testkit

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	"github.com/vektah/gqlparser/v2/validator/rules"

	"github.com/alkem-io/server-go/internal/budgetschema"

	"github.com/alkem-io/server-go/internal/config"
)

const budgetFile = "db/budgets.tsv"

// BudgetWarmups and BudgetMeasurements are how many requests a budget test sends. A wall-time gate needs five
// warm-ups and fifty measurements for its p95. Where wall time is only reported (LATENCY_REPORT_ONLY, a -race
// build) five requests are enough: the SQL count is asserted on every sample, cold and warm. Five and not two
// because the callers were written against 55: some lead with up to four samples from earlier steps of the test,
// and one alternates between two states and reads the first one back, which needs an odd count.
var BudgetWarmups, BudgetMeasurements = budgetSampleCounts(config.IntegrationLatencyReportOnly() || raceEnabled)

func budgetSampleCounts(reportOnly bool) (warmups, measurements int) {
	if reportOnly {
		return 1, 4
	}
	return 5, 50
}

type QueryBudget struct {
	MaxSQL int
	MaxMS  int
}

type BudgetControl struct {
	Host    string
	Name    string
	MinP95  time.Duration
	MaxP95  time.Duration
	Samples []BudgetSample
}

type BudgetSample struct {
	SQLQueries  int
	SQLControls int
	Elapsed     time.Duration
}

var (
	budgetsOnce  sync.Once
	budgets      map[string]QueryBudget
	budgetsErr   error
	servedSchema *ast.Schema
)

// Budget derives the limits from the root fields in the executed operation document.
func Budget(t testing.TB, document string) QueryBudget {
	t.Helper()
	limit, _ := budgetForOperation(t, document)
	return limit
}

func budgetForOperation(t testing.TB, document string) (QueryBudget, []string) {
	t.Helper()
	loadDeclaredBudgets(t)
	limit, roots, err := operationBudget(document, budgets, servedSchema)
	if err != nil {
		t.Fatalf("operation budget: %v", err)
	}
	return limit, roots
}

func loadDeclaredBudgets(t testing.TB) {
	t.Helper()
	budgetsOnce.Do(func() {
		root, err := repoRoot()
		if err != nil {
			budgetsErr = err
			return
		}
		servedSchema, budgetsErr = budgetschema.Load(filepath.Join(root, budgetschema.ServedDirectory))
		if budgetsErr == nil {
			budgets, budgetsErr = loadBudgets()
		}
	})
	if budgetsErr != nil {
		t.Fatalf("budgets: %v", budgetsErr)
	}
}

func operationBudget(document string, declared map[string]QueryBudget, schema *ast.Schema) (QueryBudget, []string, error) {
	operation, err := parser.ParseQuery(&ast.Source{Name: "budget operation", Input: document})
	if err != nil {
		return QueryBudget{}, nil, err
	}
	if len(operation.Operations) != 1 || (operation.Operations[0].Operation != ast.Query && operation.Operations[0].Operation != ast.Mutation) {
		return QueryBudget{}, nil, fmt.Errorf("budget requires exactly one query or mutation operation")
	}
	if errs := validator.ValidateWithRules(schema, operation, rules.NewDefaultRules()); len(errs) > 0 {
		return QueryBudget{}, nil, errs
	}
	fields := map[string]string{}
	collectBudgetFields(operation.Operations[0].SelectionSet, fields)
	served := budgetschema.Fields(schema, operation.Operations[0].Operation)
	aliases := make([]string, 0, len(fields))
	for alias := range fields {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	limit := QueryBudget{}
	roots := make([]string, 0, len(fields))
	for _, alias := range aliases {
		root := fields[alias]
		if !slices.Contains(served, root) {
			return QueryBudget{}, nil, fmt.Errorf("unserved %s root %q", operation.Operations[0].Operation, root)
		}
		if slices.Contains(budgetschema.Fields(schema, ast.Query), root) && slices.Contains(budgetschema.Fields(schema, ast.Mutation), root) {
			return QueryBudget{}, nil, fmt.Errorf("budget row %q is served on both Query and Mutation", root)
		}
		budget, ok := declared[root]
		if !ok {
			return QueryBudget{}, nil, fmt.Errorf("no budget declared for root field %q in %s", root, budgetFile)
		}
		limit.MaxSQL += budget.MaxSQL
		limit.MaxMS += budget.MaxMS
		roots = append(roots, root)
	}
	return limit, roots, nil
}

func collectBudgetFields(selections ast.SelectionSet, fields map[string]string) {
	for _, selection := range selections {
		switch selection := selection.(type) {
		case *ast.Field:
			fields[selection.Alias] = selection.Name
		case *ast.InlineFragment:
			collectBudgetFields(selection.SelectionSet, fields)
		case *ast.FragmentSpread:
			collectBudgetFields(selection.Definition.SelectionSet, fields)
		}
	}
}

// AnalyzeBeforeBudget analyzes a wall witness's database once, after its writes and before its warm-ups: the registry
// template it clones is sealed without statistics, so the forced generic plans would be built on missing ones, and the
// first automatic analyze would land mid-run and make every pooled connection replan.
func AnalyzeBeforeBudget(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "ANALYZE"); err != nil {
		t.Fatalf("analyze before the wall budget: %v", err)
	}
}

// AssertBudget checks every request's SQL count and nearest-rank p95 of the
// measured requests. Samples contain BudgetWarmups warmups followed by BudgetMeasurements measurements;
// callers time the real HTTP operation through reading its response body. Declared
// controls make wall time report-only when their observed p95 leaves the baseline
// range, as LATENCY_REPORT_ONLY and a -race build do; SQL counts remain enforced. Otherwise the usual wall-time gate.
func AssertBudget(t testing.TB, document string, label string, samples []BudgetSample, controls ...BudgetControl) {
	t.Helper()
	limit, queries := budgetForOperation(t, document)
	status, err := evaluateBudget(limit, samples, controls, config.IntegrationLatencyReportOnly() || raceEnabled)
	if err != nil {
		t.Errorf("%s (%s): %v", strings.Join(queries, "+"), label, err)
	}
	if status != "" {
		t.Logf("%s (%s): %s", strings.Join(queries, "+"), label, status)
	}
}

// AssertNamedBudget is AssertBudget for a request that is no GraphQL operation, such as an MCP tool call: its row in
// db/budgets.tsv is the request's name.
func AssertNamedBudget(t testing.TB, name string, label string, samples []BudgetSample) {
	t.Helper()
	loadDeclaredBudgets(t)
	limit, ok := budgets[name]
	if !ok {
		t.Fatalf("no budget declared for %q in %s", name, budgetFile)
	}
	status, err := evaluateBudget(limit, samples, nil, config.IntegrationLatencyReportOnly() || raceEnabled)
	if err != nil {
		t.Errorf("%s (%s): %v", name, label, err)
	}
	if status != "" {
		t.Logf("%s (%s): %s", name, label, status)
	}
}

func checkBudget(limit QueryBudget, samples []BudgetSample) error {
	_, err := evaluateBudget(limit, samples, nil, false)
	return err
}

func evaluateBudget(limit QueryBudget, samples []BudgetSample, controls []BudgetControl, reportOnly bool) (string, error) {
	for i, sample := range samples {
		if sample.SQLQueries < 0 || sample.SQLQueries > limit.MaxSQL {
			return "", fmt.Errorf("sample %d: %d SQL queries, budget %d", i+1, sample.SQLQueries, limit.MaxSQL)
		}
	}
	p95, err := budgetP95(samples)
	if err != nil {
		return "", err
	}
	drift, err := budgetControlDrift(controls)
	if err != nil {
		return "", err
	}
	if reportOnly {
		return fmt.Sprintf("wall p95=%s baseline ceiling=%dms; shared-runner report only; SQL count enforced", p95, limit.MaxMS), nil
	}
	if len(drift) != 0 {
		return fmt.Sprintf("wall p95=%s ceiling=%dms; indeterminate under control drift; pending clean-host confirmation: %s", p95, limit.MaxMS, strings.Join(drift, "; ")), nil
	}
	if p95 > time.Duration(limit.MaxMS)*time.Millisecond {
		return "", fmt.Errorf("wall p95 %s, budget %dms", p95, limit.MaxMS)
	}
	return "", nil
}

func budgetControlDrift(controls []BudgetControl) ([]string, error) {
	drift := []string{}
	for _, control := range controls {
		if control.Host == "" || control.Name == "" || control.MinP95 <= 0 || control.MaxP95 < control.MinP95 {
			return nil, fmt.Errorf("invalid control declaration %q", control.Name)
		}
		observed, err := budgetP95(control.Samples)
		if err != nil {
			return nil, fmt.Errorf("control %s: %w", control.Name, err)
		}
		if observed < control.MinP95 || observed > control.MaxP95 {
			drift = append(drift, fmt.Sprintf("%s/%s p95=%s outside [%s,%s]", control.Host, control.Name, observed, control.MinP95, control.MaxP95))
		}
	}
	return drift, nil
}

func budgetP95(samples []BudgetSample) (time.Duration, error) {
	if len(samples) != BudgetWarmups+BudgetMeasurements {
		return 0, fmt.Errorf("got %d samples, need %d warmups and %d measurements", len(samples), BudgetWarmups, BudgetMeasurements)
	}
	elapsed := make([]time.Duration, 0, BudgetMeasurements)
	for i, sample := range samples {
		if sample.Elapsed <= 0 {
			return 0, fmt.Errorf("sample %d: elapsed time must be positive, got %s", i+1, sample.Elapsed)
		}
		if i >= BudgetWarmups {
			elapsed = append(elapsed, sample.Elapsed)
		}
	}
	slices.Sort(elapsed)
	return elapsed[(95*BudgetMeasurements+99)/100-1], nil
}

func loadBudgets() (map[string]QueryBudget, error) {
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(root, budgetFile)) //nolint:gosec // repo-relative manifest
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseBudgets(f)
}

func parseBudgets(r io.Reader) (map[string]QueryBudget, error) {
	out := map[string]QueryBudget{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "query\t") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			return nil, fmt.Errorf("malformed budget line %q", line)
		}
		name := strings.TrimSpace(parts[0])
		if name == "" {
			return nil, fmt.Errorf("empty budget query name")
		}
		if _, exists := out[name]; exists {
			return nil, fmt.Errorf("duplicate budget for %q", name)
		}
		maxSQL, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			return nil, fmt.Errorf("bad max_sql for %q: %w", name, err)
		}
		if maxSQL < 0 {
			return nil, fmt.Errorf("max_sql for %q must be nonnegative", name)
		}
		maxMS, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil {
			return nil, fmt.Errorf("bad max_ms for %q: %w", name, err)
		}
		if maxMS <= 0 || int64(maxMS) > int64((1<<63-1)/time.Millisecond) {
			return nil, fmt.Errorf("max_ms for %q must be positive and fit in time.Duration", name)
		}
		out[name] = QueryBudget{MaxSQL: maxSQL, MaxMS: maxMS}
	}
	return out, sc.Err()
}

// repoRoot walks up from this file to the directory holding go.mod.
func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("cannot locate testkit source")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", file)
		}
		dir = parent
	}
}
