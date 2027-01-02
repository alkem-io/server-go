package graphql_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	restadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const spaceEventsWidgetDocument = `query SpaceEventsWidget($space: UUID!, $from: DateTime!) {
  spaceEvents(space: $space, from: $from, first: 3) {
    edges { node {
      id about { displayName }
      space { id about { displayName } }
      content { ... on EventContent { startsAt startsOn allDay rollUp calendarLinks { provider url } } }
    } }
    pageInfo { endCursor hasNextPage }
  }
}`

func TestSpaceEventsWindowRollsUpDirectChildrenAndPagesAllowedEvents(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	event := func(owner uuid.UUID, name, schedule string, allDay, rollsUp bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		var startsAt *time.Time
		var startsOn *string
		var zone *string
		if allDay {
			startsOn = &schedule
		} else {
			start, err := time.Parse(time.RFC3339, schedule)
			require.NoError(t, err)
			startsAt, zone = &start, new("UTC")
		}
		err := f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,starts_at,starts_on,timezone,roll_up,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,$2,NULL,NULL,$3),'event',$4,$5,$6,$7,$8) RETURNING id`,
			owner, name, f.admin, startsAt, startsOn, zone, rollsUp, f.member).Scan(&id)
		require.NoError(t, err)

		return id
	}
	_ = event(f.second, "Unreadable child event", "2030-05-01T09:00:00Z", false, true)
	allDay := event(f.space, "Root all-day", "2030-05-02", true, false)
	childOnly := event(f.first, "Child own", "2030-05-02T08:00:00Z", false, false)
	childRolls := event(f.first, "Child rolls up", "2030-05-02T09:00:00Z", false, true)
	grandchild := event(f.grandchild, "Grandchild rolls up", "2030-05-02T10:00:00Z", false, true)
	rootLast := event(f.space, "Root later", "2030-05-03T08:00:00Z", false, false)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member')`,
		f.member, f.first, f.grandchild)
	require.NoError(t, err)
	// the location column takes any JSON its writers accept: a value of another shape reads as no location, never a failure
	_, err = f.pool.Exec(ctx, `UPDATE profile SET location=CASE entity_id WHEN $1 THEN '{"city":7}'::jsonb ELSE '"Amsterdam"'::jsonb END
 WHERE entity_id IN ($1,$2)`, allDay, childRolls)
	require.NoError(t, err)

	const query = `query($space:UUID!,$include:Boolean,$first:Int,$after:String,$from:DateTime,$to:DateTime){
  spaceEvents(space:$space,includeSubspaces:$include,first:$first,after:$after,from:$from,to:$to){
   edges{node{id space{id about{displayName}} about{displayName} author{id about{displayName}} publishedBy{id}
    content{... on EventContent{startsOn startsAt allDay rollUp location calendarLinks{provider url}}}}}
   pageInfo{hasNextPage hasPreviousPage endCursor}
  }}`
	type calendarEdge struct {
		Node struct {
			ID     uuid.UUID
			Author struct {
				ID    uuid.UUID
				About struct{ DisplayName string }
			}
			PublishedBy struct{ ID uuid.UUID }
			Space       struct {
				ID    uuid.UUID
				About struct{ DisplayName string }
			}
			Content struct {
				StartsOn      *string
				StartsAt      *time.Time
				AllDay        bool
				RollUp        bool
				Location      *string
				CalendarLinks []struct{ Provider, URL string }
			}
		}
	}
	type calendarPage struct {
		Edges    []calendarEdge
		PageInfo struct {
			HasNextPage, HasPreviousPage bool
			EndCursor                    string
		}
	}
	read := func(caller, owner uuid.UUID, input map[string]any) calendarPage {
		t.Helper()
		input["space"] = owner
		response := f.do(t, caller, query, input)
		require.Empty(t, response.Errors)
		var page calendarPage
		require.NoError(t, json.Unmarshal(response.Data["spaceEvents"], &page))
		return page
	}
	ids := func(page calendarPage) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(page.Edges))
		for _, edge := range page.Edges {
			out = append(out, edge.Node.ID)
		}
		return out
	}
	root := read(f.member, f.space, map[string]any{"first": 2})
	require.Equal(t, []uuid.UUID{allDay, childRolls}, ids(root))
	require.True(t, root.PageInfo.HasNextPage)
	for _, edge := range root.Edges {
		require.Equal(t, f.admin, edge.Node.Author.ID)
		require.NotEmpty(t, edge.Node.Author.About.DisplayName)
		require.Equal(t, f.member, edge.Node.PublishedBy.ID)
	}
	require.True(t, root.Edges[0].Node.Content.AllDay)
	require.Nil(t, root.Edges[0].Node.Content.Location)
	require.Nil(t, root.Edges[1].Node.Content.Location)
	require.Equal(t, "2030-05-02", *root.Edges[0].Node.Content.StartsOn)
	require.Len(t, root.Edges[0].Node.Content.CalendarLinks, 3)
	ics := root.Edges[0].Node.Content.CalendarLinks[2]
	require.Equal(t, "ics", ics.Provider)
	require.Equal(t, app.CalendarICSPath(allDay), ics.URL)
	witnessCalendarDownload(t, f, allDay, ics.URL)
	require.Equal(t, f.first, root.Edges[1].Node.Space.ID)
	require.Equal(t, "First", root.Edges[1].Node.Space.About.DisplayName)
	more := read(f.member, f.space, map[string]any{"first": 2, "after": root.PageInfo.EndCursor})
	require.Equal(t, []uuid.UUID{rootLast}, ids(more))
	require.True(t, more.PageInfo.HasPreviousPage)
	require.False(t, more.PageInfo.HasNextPage)
	require.Equal(t, []uuid.UUID{allDay, rootLast}, ids(read(f.member, f.space, map[string]any{"include": false})))
	require.Equal(t, []uuid.UUID{childOnly, childRolls, grandchild}, ids(read(f.member, f.first, map[string]any{})))
	require.Equal(t, []uuid.UUID{childOnly, childRolls, grandchild}, ids(read(f.member, f.first, map[string]any{"include": true})))
	require.Equal(t, []uuid.UUID{childRolls}, ids(read(f.member, f.space, map[string]any{
		"from": "2030-05-02T08:00:00Z", "to": "2030-05-03T08:00:00Z",
	})))

	// the legacy widget's strict isAfter is retained
	// (client-web/src/main/crdPages/space/hooks/useCrdCalendarSidebar.ts:34–36).
	require.Equal(t, []uuid.UUID{childRolls}, ids(read(f.member, f.space, map[string]any{
		"first": 3, "from": "2030-05-02T00:00:00Z", "to": "2030-05-03T00:00:00Z",
	})))

	testkit.AnalyzeBeforeBudget(t, f.pool)
	for _, budget := range []struct {
		name, document string
		input          map[string]any
		attribution    bool
	}{
		{"widget", spaceEventsWidgetDocument, map[string]any{"space": f.space, "from": "2030-05-01T00:00:00Z"}, false},
		{"rich calendar", query, map[string]any{"space": f.space, "from": "2030-05-01T00:00:00Z", "first": 500}, true},
	} {
		t.Run(budget.name+" budget", func(t *testing.T) {
			calendar := calendarBudgetFixture(t, f)
			samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
			for range cap(samples) {
				start := time.Now()
				result := calendar.do(t, f.member, budget.document, budget.input)
				elapsed := time.Since(start)
				require.Empty(t, result.Errors)
				var page calendarPage
				require.NoError(t, json.Unmarshal(result.Data["spaceEvents"], &page))
				require.Equal(t, []uuid.UUID{allDay, childRolls, rootLast}, ids(page))
				if budget.attribution {
					for _, edge := range page.Edges {
						require.Equal(t, f.admin, edge.Node.Author.ID)
						require.Equal(t, f.member, edge.Node.PublishedBy.ID)
					}
				}
				require.Equal(t, 4, result.Extensions.SQLQueries)
				require.Equal(t, 2, result.Extensions.SQLControls)
				samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQLQueries,
					SQLControls: result.Extensions.SQLControls, Elapsed: elapsed})
			}
			testkit.AssertBudget(t, budget.document, "member "+budget.name+" with own and inherited events", samples)
		})
	}

	_, err = f.pool.Exec(ctx, `UPDATE space SET settings=settings||'{"events_from_subspaces":false}' WHERE id IN ($1,$2)`, f.space, f.first)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{allDay, rootLast}, ids(read(f.member, f.space, map[string]any{})))
	require.Equal(t, []uuid.UUID{childOnly, childRolls}, ids(read(f.member, f.first, map[string]any{})))
	require.Equal(t, []uuid.UUID{childOnly, childRolls}, ids(read(f.member, f.first, map[string]any{"include": true})))
	require.Empty(t, read(f.stranger, f.space, map[string]any{}).Edges)
	require.Empty(t, read(uuid.Nil, f.space, map[string]any{}).Edges)
	require.Equal(t, []uuid.UUID{allDay, rootLast}, ids(read(f.member, f.space, map[string]any{"first": 501})), "above the maximum is a full page, never refused (#237)")
	f.refused(t, f.do(t, f.member, query, map[string]any{"space": f.space, "first": 0}), "VALIDATION")
	f.refused(t, f.do(t, f.member, query, map[string]any{"space": f.first, "after": root.PageInfo.EndCursor}), "VALIDATION")
}

func calendarBudgetFixture(t *testing.T, fixture *spaceWritesFixture) spaceWritesFixture {
	t.Helper()
	config := fixture.pool.Config().Copy()
	config.MaxConns = 1
	config.ConnConfig.Tracer = postgres.SQLTracer{}
	config.AfterConnect = pgscope.PrepareConnection
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := registeredStore(t, pgscope.New(pool))
	reader := &app.SubtreeService{Repository: store, Faces: store}
	svc := &app.Services{SpaceEvents: &app.SpaceEvents{Repo: store, Reader: reader}}
	fixtureCopy := *fixture
	fixtureCopy.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives(),
	}), true, false)
	return fixtureCopy
}

func witnessCalendarDownload(t *testing.T, f *spaceWritesFixture, event uuid.UUID, link string) {
	t.Helper()
	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	router := chi.NewRouter()
	router.Method(http.MethodGet, restadapter.CalendarICSRoute, restadapter.CalendarICS(
		&app.BootService{Reader: &app.SubtreeService{Repository: store, Faces: store, Accounts: store}}, zap.NewNop(),
	))
	get := func(actor uuid.UUID, path string) *httptest.ResponseRecorder {
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == uuid.Nil})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		return w
	}
	member := get(f.member, link)
	require.Equal(t, http.StatusOK, member.Code)
	require.Equal(t, "text/calendar; charset=utf-8", member.Header().Get("Content-Type"))
	require.Equal(t, "private, no-store", member.Header().Get("Cache-Control"))
	require.Contains(t, member.Body.String(), "UID:"+event.String()+"\r\n")
	require.Contains(t, member.Body.String(), "DTSTART;VALUE=DATE:20300502\r\nDTEND;VALUE=DATE:20300503\r\n")
	require.Contains(t, member.Body.String(), "SUMMARY:Root all-day\r\n")
	require.Equal(t, http.StatusNotFound, get(f.stranger, link).Code)
	require.Equal(t, http.StatusNotFound, get(f.member, app.CalendarICSPath(uuid.New())).Code)
	anon := get(uuid.Nil, link)
	require.Equal(t, http.StatusFound, anon.Code)
	require.Equal(t, "/login?returnUrl="+url.QueryEscape(link), anon.Header().Get("Location"))
}
