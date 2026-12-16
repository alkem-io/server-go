package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/budgetschema"
)

// These tests prove the gate's arithmetic, so they use the gate's sample counts whatever the build.
func init() { BudgetWarmups, BudgetMeasurements = budgetSampleCounts(false) }

func budgetSamples() []BudgetSample {
	samples := make([]BudgetSample, BudgetWarmups+BudgetMeasurements)
	for i := range samples {
		samples[i] = BudgetSample{SQLQueries: 1, Elapsed: 10 * time.Millisecond}
	}
	return samples
}

func TestCheckBudgetNearestRank(t *testing.T) {
	samples := budgetSamples()
	for i := range BudgetWarmups {
		samples[i].Elapsed = time.Hour
	}
	for i := range BudgetMeasurements {
		samples[BudgetWarmups+i].Elapsed = time.Duration(BudgetMeasurements-i) * time.Millisecond
	}
	limit := QueryBudget{MaxSQL: 1, MaxMS: 48}
	if err := checkBudget(limit, samples); err != nil {
		t.Fatalf("48th sorted measurement equals ceiling: %v", err)
	}
	samples[BudgetWarmups+2].Elapsed += time.Nanosecond
	if err := checkBudget(limit, samples); err == nil || !strings.Contains(err.Error(), "wall p95") {
		t.Fatalf("48th sorted measurement exceeds ceiling: got %v", err)
	}
}

func TestCheckBudgetRejectsInvalidSamples(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]BudgetSample) []BudgetSample
		want   string
	}{
		{"missing samples", func(s []BudgetSample) []BudgetSample { return s[:0] }, "need 5 warmups and 50 measurements"},
		{"missing warmups", func(s []BudgetSample) []BudgetSample { return s[:50] }, "need 5 warmups and 50 measurements"},
		{"one short", func(s []BudgetSample) []BudgetSample { return s[:54] }, "need 5 warmups and 50 measurements"},
		{"one extra", func(s []BudgetSample) []BudgetSample { return append(s, s[0]) }, "need 5 warmups and 50 measurements"},
		{"warmup SQL", func(s []BudgetSample) []BudgetSample { s[0].SQLQueries = 2; return s }, "sample 1: 2 SQL queries"},
		{"measured SQL", func(s []BudgetSample) []BudgetSample { s[54].SQLQueries = 2; return s }, "sample 55: 2 SQL queries"},
		{"negative SQL", func(s []BudgetSample) []BudgetSample { s[5].SQLQueries = -1; return s }, "sample 6: -1 SQL queries"},
		{"missing timing", func(s []BudgetSample) []BudgetSample { s[5].Elapsed = 0; return s }, "elapsed time must be positive"},
		{"invalid warmup timing", func(s []BudgetSample) []BudgetSample { s[0].Elapsed = -1; return s }, "elapsed time must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkBudget(QueryBudget{MaxSQL: 1, MaxMS: 50}, tc.change(budgetSamples()))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestParseBudgets(t *testing.T) {
	manifest := "query\tmax_sql\tmax_ms\tnote\n# comment\n\nviewer\t 6 \t 50 \tboot\nstatic\t0\t1\tno SQL\n"
	got, err := parseBudgets(strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["viewer"] != (QueryBudget{MaxSQL: 6, MaxMS: 50}) || got["static"] != (QueryBudget{MaxSQL: 0, MaxMS: 1}) {
		t.Fatalf("parsed budgets: %#v", got)
	}
}

func TestParseBudgetsRejectsInvalidLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		want string
	}{
		{"missing max_ms", "viewer\t6", "malformed"},
		{"empty max_ms", "viewer\t6\t\tnote", "max_ms"},
		{"zero max_ms", "viewer\t6\t0", "max_ms"},
		{"negative max_ms", "viewer\t6\t-1", "max_ms"},
		{"fractional max_ms", "viewer\t6\t1.5", "max_ms"},
		{"nonnumeric max_ms", "viewer\t6\tNaN", "max_ms"},
		{"duration overflow", "viewer\t6\t9223372036855", "max_ms"},
		{"integer overflow", "viewer\t6\t999999999999999999999999", "max_ms"},
		{"negative max_sql", "viewer\t-1\t50", "max_sql"},
		{"nonnumeric max_sql", "viewer\tx\t50", "max_sql"},
		{"empty query", " \t6\t50", "malformed"},
		{"duplicate query", "viewer\t6\t50\nviewer\t1\t1", "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseBudgets(strings.NewReader(tc.row))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestControlledBudgetAlwaysEnforcesWork(t *testing.T) {
	samples := budgetSamples()
	controls := []BudgetControl{{Host: "bench-host", Name: "reference", MinP95: time.Millisecond, MaxP95: 2 * time.Millisecond, Samples: budgetSamples()}}
	status, err := evaluateBudget(QueryBudget{MaxSQL: 1, MaxMS: 5}, samples, controls, false)
	if err != nil || !strings.Contains(status, "indeterminate under control drift") {
		t.Fatalf("drift must report timing without accepting it: status=%q err=%v", status, err)
	}
	samples[BudgetWarmups].SQLQueries = 2
	if _, err = evaluateBudget(QueryBudget{MaxSQL: 1, MaxMS: 5}, samples, controls, false); err == nil || !strings.Contains(err.Error(), "2 SQL queries") {
		t.Fatalf("SQL violation must fail even when timing is indeterminate: %v", err)
	}
}

func TestControlledBudgetEnforcesWallWithStableControls(t *testing.T) {
	controls := []BudgetControl{{Host: "bench-host", Name: "reference", MinP95: 9 * time.Millisecond, MaxP95: 11 * time.Millisecond, Samples: budgetSamples()}}
	if _, err := evaluateBudget(QueryBudget{MaxSQL: 1, MaxMS: 5}, budgetSamples(), controls, false); err == nil || !strings.Contains(err.Error(), "wall p95") {
		t.Fatalf("stable controls must enforce the unchanged time ceiling: %v", err)
	}
	controls[0].Samples = nil
	if _, err := evaluateBudget(QueryBudget{MaxSQL: 1, MaxMS: 50}, budgetSamples(), controls, false); err == nil || !strings.Contains(err.Error(), "control reference") {
		t.Fatalf("missing controls must never imply latency acceptance: %v", err)
	}
}

func TestReportOnlyBudgetStillRejectsWorkRegression(t *testing.T) {
	samples := budgetSamples()
	limit := QueryBudget{MaxSQL: 1, MaxMS: 1}
	status, err := evaluateBudget(limit, samples, nil, true)
	if err != nil || !strings.Contains(status, "baseline ceiling=1ms") {
		t.Fatalf("timing must be reported beside baseline: %q %v", status, err)
	}
	samples[0].SQLQueries = 2
	if _, err := evaluateBudget(limit, samples, nil, true); err == nil {
		t.Fatal("report-only timing must not hide SQL regressions")
	}
	samples[0].SQLQueries = 1
	samples[0].Elapsed = 0
	if _, err := evaluateBudget(limit, samples, nil, true); err == nil {
		t.Fatal("report-only timing must not admit missing observations")
	}
}

func TestReportOnlyRunSendsFiveRequestsAndKeepsTheSQLCount(t *testing.T) {
	warmups, measurements := budgetSampleCounts(true)
	if warmups+measurements != 5 {
		t.Fatalf("report-only run sends %d warm-ups and %d measurements, want five requests", warmups, measurements)
	}
	BudgetWarmups, BudgetMeasurements = warmups, measurements
	t.Cleanup(func() { BudgetWarmups, BudgetMeasurements = budgetSampleCounts(false) })
	limit := QueryBudget{MaxSQL: 1, MaxMS: 1}
	for regressed := range warmups + measurements {
		samples := budgetSamples()
		if _, err := evaluateBudget(limit, samples, nil, true); err != nil {
			t.Fatalf("five samples within the SQL budget: %v", err)
		}
		samples[regressed].SQLQueries = 2
		if _, err := evaluateBudget(limit, samples, nil, true); err == nil {
			t.Fatalf("sample %d over the SQL budget must fail in a report-only run", regressed+1)
		}
	}
	if _, err := evaluateBudget(limit, make([]BudgetSample, 55), nil, true); err == nil {
		t.Fatal("a run with the gate's 55 samples must be refused where five are expected")
	}
}

func TestReportOnlyBudgetValidatesControls(t *testing.T) {
	controls := []BudgetControl{{Host: "bench-host", Name: "reference", MinP95: time.Millisecond, MaxP95: 2 * time.Millisecond, Samples: budgetSamples()}}
	limit := QueryBudget{MaxSQL: 1, MaxMS: 1}
	if _, err := evaluateBudget(limit, budgetSamples(), controls, true); err != nil {
		t.Fatalf("valid drifting controls must allow timing report: %v", err)
	}
	controls[0].Samples = nil
	if _, err := evaluateBudget(limit, budgetSamples(), controls, true); err == nil || !strings.Contains(err.Error(), "control reference") {
		t.Fatalf("missing control observations must fail: %v", err)
	}
	controls[0].Samples = budgetSamples()
	controls[0].Name = ""
	if _, err := evaluateBudget(limit, budgetSamples(), controls, true); err == nil || !strings.Contains(err.Error(), "invalid control declaration") {
		t.Fatalf("malformed control declarations must fail: %v", err)
	}
}

func TestOperationBudgetUsesQueryFieldsInsteadOfLabels(t *testing.T) {
	schema := budgetTestSchema(t, "")
	declared := map[string]QueryBudget{"spaces": {MaxSQL: 6, MaxMS: 100}, "viewer": {MaxSQL: 6, MaxMS: 50}, "config": {MaxSQL: 1, MaxMS: 50}, "inspectAccess": {MaxSQL: 5, MaxMS: 50}}
	for _, scenario := range []struct {
		name, document string
		limit          QueryBudget
		roots          string
	}{
		{"declared mutation", `mutation Inspect{inspectAccess(actor:"actor",target:"target"){actor}}`, QueryBudget{5, 50}, "inspectAccess"},
		{"explore alias", `{explore:spaces(filter:{mostActiveDays:30}){edges{node{id}}}}`, QueryBudget{6, 100}, "spaces"},
		{"combined boot", `{viewer{id} spaces{edges{node{id}}}}`, QueryBudget{12, 150}, "spaces,viewer"},
		{"root fragments", `query Boot {...Root ... on Query{viewer{id}}} fragment Root on Query{config{platformId}}`, QueryBudget{7, 100}, "config,viewer"},
		{"merged selections", `{config{platformId} ...Root} fragment Root on Query{config{languages}}`, QueryBudget{1, 50}, "config"},
		{"separate aliases", `{first:config{platformId} second:config{languages}}`, QueryBudget{2, 100}, "config,config"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			limit, roots, err := operationBudget(scenario.document, declared, schema)
			if err != nil || limit != scenario.limit || strings.Join(roots, ",") != scenario.roots {
				t.Fatalf("operation limits=%v roots=%v err=%v, want %v %s", limit, roots, err, scenario.limit, scenario.roots)
			}
		})
	}
}

func TestOperationBudgetRefusesUndeclaredAndAmbiguousRoots(t *testing.T) {
	schema := budgetTestSchema(t, "")
	declared := map[string]QueryBudget{"viewer": {MaxSQL: 6, MaxMS: 50}}
	for _, scenario := range []struct{ document, diagnostic string }{
		{`explore`, "Unexpected Name"},
		{`{notServed{id}}`, `Cannot query field "notServed"`},
		{`{config{platformId}}`, `no budget declared for root field "config"`},
		{`mutation{spaces{edges{node{id}}}}`, `Cannot query field "spaces" on type "Mutation"`},
		{`{viewer{idd}}`, `Cannot query field "idd"`},
		{`{viewer(unknown:true){id}}`, `Unknown argument "unknown"`},
		{`query First{viewer{id}} query Second{viewer{id}}`, "exactly one query"},
		{`subscription{viewer{id}}`, "exactly one query"},
		{`{...Missing}`, "Unknown fragment"},
		{`{...Cycle} fragment Cycle on Query{...Cycle}`, "Cannot spread fragment"},
		{`{... on Query{...Missing}}`, "Unknown fragment"},
		{`{...Root} fragment Root on Query{...Missing}`, "Unknown fragment"},
		{`{same:viewer{id} same:notServed{id}}`, "conflict"},
	} {
		t.Run(scenario.document, func(t *testing.T) {
			_, _, err := operationBudget(scenario.document, declared, schema)
			if err == nil || !strings.Contains(err.Error(), scenario.diagnostic) {
				t.Fatalf("error=%v, want %s", err, scenario.diagnostic)
			}
		})
	}
}

func TestAssertBudgetRejectsUndeclaredRootWithoutDatabase(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "-test.run=^TestBudgetOperationProcess$", "--", "--budget-operation", `{notServed{id}}`) // #nosec G204 -- os.Executable resolves this test binary; all arguments are fixed.
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), `Cannot query field "notServed"`) {
		t.Fatalf("missing root must fail the ordinary test process: err=%v output=%s", err, output)
	}
}

func TestBudgetOperationProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--budget-operation" {
		return
	}
	AssertBudget(t, os.Args[len(os.Args)-1], "unseeded missing-root witness", budgetSamples())
}

func TestAssertBudgetParsesTheExecutedQuery(t *testing.T) {
	AssertBudget(t, `{explore:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]}){edges{node{id}}}}`, "explore is a spaces variant", budgetSamples())
	limit := Budget(t, `{first:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]}){edges{node{id}}} second:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]}){edges{node{id}}}}`)
	if limit != (QueryBudget{MaxSQL: 12, MaxMS: 200}) {
		t.Fatalf("combined operation limits=%v", limit)
	}
}

func budgetTestSchema(t *testing.T, extra string) *ast.Schema {
	t.Helper()
	directory := t.TempDir()
	source := `type Query {spaces(filter: SpacesFilter): SpaceConnection! viewer: Viewer! config: Config!}
 type Mutation {inspectAccess(actor: ID!, target: ID!): Inspection!}
 type Subscription {viewer: Viewer!}
 input SpacesFilter {mostActiveDays: Int}
 type SpaceConnection {edges: [SpaceEdge!]!}
 type SpaceEdge {node: Space!}
 type Space {id: ID!}
 type Viewer {id: ID!}
 type Config {platformId: ID! languages: [String!]!}
 type Inspection {actor: ID!}
 ` + extra
	if err := os.WriteFile(filepath.Join(directory, "schema.graphql"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	schema, err := budgetschema.Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestOperationBudgetRefusesDualRootNames(t *testing.T) {
	schema := budgetTestSchema(t, `extend type Mutation {viewer: Viewer!}`)
	for _, document := range []string{`{viewer{id}}`, `mutation{viewer{id}}`} {
		_, _, err := operationBudget(document, map[string]QueryBudget{"viewer": {MaxSQL: 1, MaxMS: 1}}, schema)
		if err == nil || !strings.Contains(err.Error(), "served on both Query and Mutation") {
			t.Fatalf("ambiguous root: %v", err)
		}
	}
}
