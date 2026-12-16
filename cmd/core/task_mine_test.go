package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// myTasks pages the effective viewer's open assigned tasks that it may READ, due first, undated last,
// by (due, id). Assignments are seeded as an assignment writes them: a core.assignee label with actor_id = the assignee.

const myTasksQuery = `query($first:Int,$after:String){myTasks(first:$first,after:$after){totalCount
 edges{cursor node{id url space{id}}} pageInfo{hasNextPage endCursor}}}`

type myTasksPage struct {
	Data struct {
		MyTasks struct {
			TotalCount *int
			Edges      []struct {
				Cursor string
				Node   struct {
					ID    uuid.UUID
					URL   *string
					Space struct{ ID uuid.UUID }
				}
			}
			PageInfo struct {
				HasNextPage bool
				EndCursor   *string
			}
		}
	}
	Errors     []json.RawMessage
	Extensions struct{ SQLQueries, SQLControls int }
}

func myTasksCall(t *testing.T, f *documentFixture, viewer uuid.UUID, first int, after *string) (myTasksPage, testkit.BudgetSample) {
	t.Helper()
	start := time.Now()
	response := f.graphql(t, t.Context(), viewer, myTasksQuery, map[string]any{"first": first, "after": after})
	elapsed := time.Since(start)
	var page myTasksPage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page), response.Body.String())
	require.Empty(t, page.Errors, response.Body.String())
	require.Nil(t, page.Data.MyTasks.TotalCount, "myTasks has no total")
	return page, testkit.BudgetSample{SQLQueries: page.Extensions.SQLQueries, SQLControls: page.Extensions.SQLControls, Elapsed: elapsed}
}

// myTasksWalk follows endCursor to the end and returns every task with its space, in served order.
func myTasksWalk(t *testing.T, f *documentFixture, viewer uuid.UUID, first int) [][2]uuid.UUID {
	t.Helper()
	var walked [][2]uuid.UUID
	var after *string
	for {
		page, _ := myTasksCall(t, f, viewer, first, after)
		for _, edge := range page.Data.MyTasks.Edges {
			walked = append(walked, [2]uuid.UUID{edge.Node.ID, edge.Node.Space.ID})
		}
		if !page.Data.MyTasks.PageInfo.HasNextPage {
			return walked
		}
		require.Len(t, page.Data.MyTasks.Edges, first)
		after = page.Data.MyTasks.PageInfo.EndCursor
	}
}

func TestMyTasksOverHTTP(t *testing.T) {
	// Serial: asserts a latency budget.
	f := documentFixtureWithSQLStats(t, true)
	space := func(name string, member bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,$2,'{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account'),$3)`, "tasks-"+uuid.NewString(), name, f.admin).Scan(&id))
		if member {
			_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, id)
			require.NoError(t, err)
		}
		return id
	}
	second, closed := space("Second tasks", true), space("Closed tasks", false)
	var sub uuid.UUID // a subspace: its tasks' urls climb board, subspace and space
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Sub tasks','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
		second, "tasks-"+uuid.NewString(), f.admin).Scan(&sub))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, sub)
	require.NoError(t, err)
	boards := map[uuid.UUID]uuid.UUID{}
	assignees := map[uuid.UUID]uuid.UUID{} // board -> its core.assignee choice
	for _, at := range []uuid.UUID{f.space, second, closed, sub} {
		dest := *f
		dest.space = at
		postControlsStage(t, &dest)
		board, codes := postControlsCreate(t, f, f.admin, at, postControlsBlueprint("task_board", "Board", map[string]any{}, nil))
		require.Empty(t, codes)
		boards[at] = board
		var choice uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
		 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='assignee' RETURNING id)
		 INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'assigned',$2 FROM s RETURNING id`, board, f.admin).Scan(&choice))
		assignees[board] = choice
	}
	day := func(d int) *string { s := time.Date(2027, 1, d, 9, 0, 0, 0, time.UTC).Format(time.RFC3339); return &s }
	task := func(at uuid.UUID, due *string, to ...uuid.UUID) uuid.UUID {
		t.Helper()
		data := map[string]any{}
		if due != nil {
			data["due_at"] = *due
		}
		id, codes := postControlsCreate(t, f, f.admin, boards[at], postControlsBlueprint("task", "Task", data, nil))
		require.Empty(t, codes)
		for _, actor := range to {
			_, err := f.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,actor_id) VALUES($1,$2,$3)`, id, assignees[boards[at]], actor)
			require.NoError(t, err)
		}
		return id
	}
	early, nested := task(second, day(2), f.member), task(sub, day(3), f.member)
	tiedA, tiedB := task(f.space, day(5), f.member, f.outsider), task(second, day(5), f.member)
	undated := task(f.space, nil, f.member)
	done := task(f.space, day(1), f.member)
	var doneColumn uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
	 WHERE cs.owner_entity_id=$1 AND c.settings->'is_done'='true'::jsonb`, boards[f.space]).Scan(&doneColumn))
	var moved map[string]any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$to:UUID!){movePost(id:$id,stage:$to){post{id}}}`, map[string]any{"id": done, "to": doneColumn}, &moved))
	refusedFirst := task(closed, day(3), f.member) // assigned, but the member may not READ the closed space's board
	refusedLast := task(closed, day(6), f.member)
	adminOnly := task(second, day(4), f.admin) // another actor's task
	spaceOf := map[uuid.UUID]uuid.UUID{early: second, nested: sub, tiedA: f.space, tiedB: second, undated: f.space}
	if tiedB.String() < tiedA.String() { // equal due dates order by id
		tiedA, tiedB = tiedB, tiedA
	}
	t.Run("due first across readable spaces, a stable continuation over tied dates, undated last", func(t *testing.T) {
		order := []uuid.UUID{early, nested, tiedA, tiedB, undated}
		for _, first := range []int{1, 2, 3, 20} {
			walked := myTasksWalk(t, f, f.member, first)
			ids := make([]uuid.UUID, 0, len(walked))
			for _, row := range walked {
				ids = append(ids, row[0])
				require.Equal(t, spaceOf[row[0]], row[1], "each task answers its own space")
			}
			require.Equal(t, order, ids, "first=%d", first)
		}
	})
	t.Run("each task's url is the one post(id) serves, in a space and in a subspace", func(t *testing.T) {
		page, _ := myTasksCall(t, f, f.member, 20, nil)
		require.Len(t, page.Data.MyTasks.Edges, len(spaceOf))
		for _, edge := range page.Data.MyTasks.Edges {
			var read struct{ Post struct{ URL *string } }
			require.Empty(t, f.call(t, f.member, `query($id:UUID!){post(id:$id){url}}`, map[string]any{"id": edge.Node.ID}, &read))
			require.NotNil(t, read.Post.URL, "post(id) serves a url for %s", edge.Node.ID)
			require.NotNil(t, edge.Node.URL, "myTasks serves a url for %s", edge.Node.ID)
			require.Equal(t, *read.Post.URL, *edge.Node.URL)
		}
	})
	t.Run("another actor's, a done and an unreadable task never appear", func(t *testing.T) {
		require.Equal(t, [][2]uuid.UUID{{adminOnly, second}}, myTasksWalk(t, f, f.admin, 20))
	})
	t.Run("a viewer whose only assignment it may not READ gets an empty page", func(t *testing.T) {
		page, _ := myTasksCall(t, f, f.outsider, 20, nil)
		require.Empty(t, page.Data.MyTasks.Edges)
		require.False(t, page.Data.MyTasks.PageInfo.HasNextPage)
		require.Nil(t, page.Data.MyTasks.PageInfo.EndCursor)
	})
	t.Run("a boundary cursor never names a task whose READ is refused", func(t *testing.T) {
		repo := f.services.MyTasks.Repo // the candidate read is followed by a READ that lapsed: a refused task opens and closes the page
		f.services.MyTasks.Repo = boundaryRepo{repo, app.TaskRow{ID: refusedFirst, Space: closed}, app.TaskRow{ID: refusedLast, Space: closed}}
		t.Cleanup(func() { f.services.MyTasks.Repo = repo })
		var read struct {
			MyTasks struct {
				Edges    []struct{ Cursor string }
				PageInfo struct{ StartCursor, EndCursor *string }
			}
		}
		require.Empty(t, f.call(t, f.member, `query{myTasks(first:20){edges{cursor} pageInfo{startCursor endCursor}}}`, nil, &read))
		edges := read.MyTasks.Edges
		require.Len(t, edges, len(spaceOf), "the refused tasks never appear")
		require.Equal(t, edges[0].Cursor, *read.MyTasks.PageInfo.StartCursor)
		require.Equal(t, edges[len(edges)-1].Cursor, *read.MyTasks.PageInfo.EndCursor)
	})
	t.Run("a page whose every candidate lost READ reads on past them, never hasNextPage with a null endCursor", func(t *testing.T) {
		repo := f.services.MyTasks.Repo // the first read lists only tasks whose READ then lapsed, dated before every readable task
		dated := func(d int) *time.Time { v := time.Date(2026, 12, d, 9, 0, 0, 0, time.UTC); return &v }
		f.services.MyTasks.Repo = refusedFirstRepo{repo, []app.TaskRow{{ID: refusedFirst, Space: closed, Due: dated(30)}, {ID: refusedLast, Space: closed, Due: dated(31)}}}
		t.Cleanup(func() { f.services.MyTasks.Repo = repo })
		page, _ := myTasksCall(t, f, f.member, 1, nil)
		require.Len(t, page.Data.MyTasks.Edges, 1, "the page reads on past the refused candidate")
		require.Equal(t, early, page.Data.MyTasks.Edges[0].Node.ID)
		require.True(t, page.Data.MyTasks.PageInfo.HasNextPage)
		require.NotNil(t, page.Data.MyTasks.PageInfo.EndCursor)
		walked := myTasksWalk(t, f, f.member, 1)
		ids := make([]uuid.UUID, 0, len(walked))
		for _, row := range walked {
			ids = append(ids, row[0])
		}
		require.Equal(t, []uuid.UUID{early, nested, tiedA, tiedB, undated}, ids, "no readable task is skipped")
	})
	t.Run("budget", func(t *testing.T) {
		samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
		for range cap(samples) {
			_, sample := myTasksCall(t, f, f.member, 20, nil)
			samples = append(samples, sample)
		}
		t.Logf("myTasks sql=%d controls=%d", samples[0].SQLQueries, samples[0].SQLControls)
		testkit.AssertBudget(t, myTasksQuery, "myTasks, 5 tasks in 3 spaces", samples)
	})
}

type taskReader interface {
	ReadMyTasks(context.Context, *time.Time, *uuid.UUID, int32) ([]app.TaskRow, error)
}

// boundaryRepo adds a task before and after the repository's candidate rows.
type boundaryRepo struct {
	inner         taskReader
	before, after app.TaskRow
}

func (b boundaryRepo) ReadMyTasks(ctx context.Context, due *time.Time, after *uuid.UUID, limit int32) ([]app.TaskRow, error) {
	rows, err := b.inner.ReadMyTasks(ctx, due, after, limit)
	return append(append([]app.TaskRow{b.before}, rows...), b.after), err
}

// refusedFirstRepo answers a read with no cursor with the given rows, then reads on as the repository does.
type refusedFirstRepo struct {
	inner taskReader
	first []app.TaskRow
}

func (r refusedFirstRepo) ReadMyTasks(ctx context.Context, due *time.Time, after *uuid.UUID, limit int32) ([]app.TaskRow, error) {
	if after == nil {
		return r.first, nil
	}
	return r.inner.ReadMyTasks(ctx, due, after, limit)
}
