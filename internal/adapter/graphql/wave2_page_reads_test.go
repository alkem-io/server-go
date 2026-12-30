package graphql_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestWave2DashboardActivityHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	ids := make([]uuid.UUID, 4)
	for i, actor := range []uuid.UUID{f.member, f.admin, f.admin, f.admin} {
		ids[i] = uuid.New()
		_, err := f.pool.Exec(ctx, `INSERT INTO activity(id,type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
		 VALUES($1,$2,$3,$4,$4,$5,$6,now())`, ids[i], []string{"seen", "seen", "excluded", "seen"}[i], actor, f.first, f.space, i != 3)
		require.NoError(t, err)
	}
	// Scope READ stays separate from membership: the user's own activity is in a child space.
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$1)`, f.member, f.first)
	require.NoError(t, err)
	const query = `query V2DashboardActivity($mine:Boolean,$space:UUID,$after:String){
	 activity(mine:$mine,space:$space,roles:["member"],excludeTypes:["excluded"],first:1,after:$after){
	  edges{node{id actor{id about{displayName}} subject{id entityType ... on Space{about{displayName}}} space{id url}}}
	  pageInfo{hasNextPage endCursor}
	 }
	}`
	read := func(caller uuid.UUID, variables map[string]any) struct {
		Edges []struct {
			Node struct {
				ID                    uuid.UUID
				Actor, Subject, Space *struct{ ID uuid.UUID }
			}
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   string
		}
	} {
		t.Helper()
		result := f.do(t, caller, query, variables)
		require.Empty(t, result.Errors)
		var page struct {
			Edges []struct {
				Node struct {
					ID                    uuid.UUID
					Actor, Subject, Space *struct{ ID uuid.UUID }
				}
			}
			PageInfo struct {
				HasNextPage bool
				EndCursor   string
			}
		}
		require.NoError(t, json.Unmarshal(result.Data["activity"], &page))
		return page
	}
	first := read(f.member, nil)
	require.Len(t, first.Edges, 1)
	require.True(t, first.PageInfo.HasNextPage)
	require.Equal(t, ids[1], first.Edges[0].Node.ID)
	require.Equal(t, f.admin, first.Edges[0].Node.Actor.ID)
	require.Equal(t, f.first, first.Edges[0].Node.Space.ID)
	require.Equal(t, f.first, first.Edges[0].Node.Subject.ID)
	second := read(f.member, map[string]any{"after": first.PageInfo.EndCursor})
	require.Len(t, second.Edges, 1)
	require.Equal(t, ids[0], second.Edges[0].Node.ID)
	require.False(t, second.PageInfo.HasNextPage)
	mine := read(f.member, map[string]any{"mine": true})
	require.Len(t, mine.Edges, 1)
	require.Equal(t, ids[0], mine.Edges[0].Node.ID)
	denied := read(f.stranger, map[string]any{"space": f.space})
	require.Empty(t, denied.Edges)
	// a readable scope does not admit an activity about a private subject: the round reads past it, so the page is the
	// next visible row and its cursor is that row's
	_, err = f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
		VALUES('seen',$1,$2,$3,$4)`, f.admin, f.foreign, f.first, f.space)
	require.NoError(t, err)
	masked := read(f.member, nil)
	require.Len(t, masked.Edges, 1)
	require.Equal(t, ids[1], masked.Edges[0].Node.ID)
	require.True(t, masked.PageInfo.HasNextPage)
	continuation := read(f.member, map[string]any{"after": masked.PageInfo.EndCursor})
	require.Len(t, continuation.Edges, 1)
	require.Equal(t, ids[0], continuation.Edges[0].Node.ID)
	require.False(t, continuation.PageInfo.HasNextPage)
}

func TestWave2SpaceStorageHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE storage_bucket SET max_file_size=123456, allowed_mime='{image/png}', quota_bytes=654321 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	const storageQuery = `query($id:UUID!){node(id:$id){... on Space{storage{maxFileSize allowedMimeTypes quotaBytes usedBytes can{upload}}}}}`
	storage := f.do(t, f.admin, storageQuery, map[string]any{"id": f.space})
	require.Empty(t, storage.Errors)
	require.JSONEq(t, `{"storage":{"maxFileSize":123456,"allowedMimeTypes":["image/png"],"quotaBytes":654321,"usedBytes":0,"can":{"upload":true}}}`, string(storage.Data["node"]))
	_, err = f.pool.Exec(ctx, `DELETE FROM storage_bucket WHERE entity_id=$1`, f.first)
	require.NoError(t, err)
	inherited := f.do(t, f.subAdmin, storageQuery, map[string]any{"id": f.first})
	require.Empty(t, inherited.Errors)
	require.JSONEq(t, string(storage.Data["node"]), string(inherited.Data["node"]))
	hidden := f.do(t, f.stranger, storageQuery, map[string]any{"id": f.space})
	require.Empty(t, hidden.Errors)
	require.JSONEq(t, `{"storage":null}`, string(hidden.Data["node"]))
}

func TestSpacePlanAssignmentsOverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	poolConfig := f.pool.Config()
	counter := new(spacePlanQueries)
	poolConfig.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), config.DefaultCorePolicy())
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	services := &app.Services{Boot: &app.BootService{Reader: reader, Repository: store}, Subtree: reader}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	}), true, false)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'admin',$2,$1)`, f.admin, f.first)
	require.NoError(t, err)
	var plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES('Space with a license','space') RETURNING id`).Scan(&plan))
	_, err = f.pool.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement) VALUES($1,'space-flag-save-as-template')`, plan)
	require.NoError(t, err)
	assignments := map[uuid.UUID]uuid.UUID{}
	for _, space := range []uuid.UUID{f.space, f.first} {
		var assignment uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id)
		 VALUES($1,$2) RETURNING id`, plan, space).Scan(&assignment))
		assignments[space] = assignment
	}
	const planFields = "planAssignments{id plan{name entitlements{name limit}}}"
	const query = `query($id:UUID!){subtree(root:$id,maxDepth:1,includeRoot:true){
	  edges{node{id ... on Space{entitlements{name} ` + planFields + `}}}
	}}`
	vars := map[string]any{"id": f.space}
	testkit.AnalyzeBeforeBudget(t, f.pool)
	base := f.do(t, f.admin, strings.Replace(query, planFields, "", 1), vars)
	require.Empty(t, base.Errors)
	require.Positive(t, base.Extensions.SQLQueries)
	require.Zero(t, counter.plans.Load())
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for len(samples) < cap(samples) {
		plans := counter.plans.Load()
		start := time.Now()
		reply := f.do(t, f.admin, query, vars)
		samples = append(samples, testkit.BudgetSample{
			SQLQueries: reply.Extensions.SQLQueries, SQLControls: reply.Extensions.SQLControls, Elapsed: time.Since(start),
		})
		require.Empty(t, reply.Errors)
		require.EqualValues(t, 1, counter.plans.Load()-plans, "one plan query for both spaces")
		var result struct {
			Edges []struct {
				Node struct {
					ID              uuid.UUID
					Entitlements    []struct{ Name string }
					PlanAssignments []struct {
						ID   uuid.UUID
						Plan struct {
							Name         string
							Entitlements []struct {
								Name  string
								Limit *int
							}
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(reply.Data["subtree"], &result))
		var found int
		for _, edge := range result.Edges {
			space := edge.Node
			assignment, tested := assignments[space.ID]
			if !tested {
				continue
			}
			require.Contains(t, space.Entitlements, struct{ Name string }{"space-flag-save-as-template"})
			for _, row := range space.PlanAssignments {
				if row.ID == assignment {
					found++
					require.Equal(t, "Space with a license", row.Plan.Name)
					require.Len(t, row.Plan.Entitlements, 1)
					require.Equal(t, "space-flag-save-as-template", row.Plan.Entitlements[0].Name)
					require.Nil(t, row.Plan.Entitlements[0].Limit)
				}
			}
		}
		require.Equal(t, len(assignments), found)
	}
	t.Logf("%d SQL queries with plans; %d without; exactly one plan batch only when selected", samples[0].SQLQueries, base.Extensions.SQLQueries)
	testkit.AssertBudget(t, query, "space plan assignments", samples)
}

type spacePlanQueries struct {
	postgres.SQLTracer
	plans atomic.Int32
}

func (s *spacePlanQueries) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == "BatchSpacePlanAssignments" {
		s.plans.Add(1)
	}
	return s.SQLTracer.TraceQueryStart(ctx, conn, data)
}
