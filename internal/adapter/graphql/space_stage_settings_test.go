package graphql_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

func TestSpaceStageSettingsAndCurrentStageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	const settings = `{"visible":false,"sidebar":["activity","about"],"layout":"board","description_display_mode":"collapsed","show_publish_details":false}`
	for _, target := range []uuid.UUID{f.space, f.first, f.grandchild} {
		var set uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
		 SELECT $1,id,options->>'instance_name' FROM attribute_type WHERE namespace='core' AND name='stage'
		 RETURNING id`, target).Scan(&set))
		var stage uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO choice(choice_set_id,value,sort_order,description,settings)
		 VALUES($1,'Later',20,'The selected phase',$2),($1,'First',5,NULL,'{"visible":true}') RETURNING id`, set, settings).Scan(&stage))
		_, err := f.pool.Exec(t.Context(), `UPDATE space SET current_stage_id=$2 WHERE id=$1`, target, stage)
		require.NoError(t, err)
		_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,issued_by)
		 VALUES($1,'member',$2,$3) ON CONFLICT(actor_id,role,resource_id) DO NOTHING`, f.member, target, f.admin)
		require.NoError(t, err)

		const query = `query($id:UUID!){node(id:$id){... on Space{
		 stages{id name sortOrder settings}
		 currentStage{id description settings}
		 stagePolicy{min max protectedFirst}
		}}}`
		result := f.do(t, f.admin, query, map[string]any{"id": target})
		require.Empty(t, result.Errors)
		var node struct {
			Stages []struct {
				ID        uuid.UUID
				Name      string
				SortOrder int
				Settings  json.RawMessage
			}
			StagePolicy  json.RawMessage
			CurrentStage *struct {
				ID          uuid.UUID
				Description string
				Settings    json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(result.Data["node"], &node))
		require.Len(t, node.Stages, 2)
		require.Equal(t, "First", node.Stages[0].Name)
		require.Equal(t, stage, node.Stages[1].ID)
		require.JSONEq(t, settings, string(node.Stages[1].Settings))
		require.NotNil(t, node.CurrentStage)
		require.Equal(t, stage, node.CurrentStage.ID)
		require.Equal(t, "The selected phase", node.CurrentStage.Description)
		require.JSONEq(t, settings, string(node.CurrentStage.Settings))
		require.JSONEq(t, `{"min":1,"max":8,"protectedFirst":0}`, string(node.StagePolicy))

		current := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{currentStage{id}}}}`, map[string]any{"id": target})
		require.Empty(t, current.Errors)
		require.JSONEq(t, `{"currentStage":{"id":"`+stage.String()+`"}}`, string(current.Data["node"]))

		member := f.do(t, f.member, query, map[string]any{"id": target})
		require.Empty(t, member.Errors)
		require.JSONEq(t, string(result.Data["node"]), string(member.Data["node"]))

		for _, viewer := range []uuid.UUID{f.stranger, uuid.Nil} {
			denied := f.do(t, viewer, query, map[string]any{"id": target})
			require.Empty(t, denied.Errors)
			var hidden struct{ CurrentStage, Stages, StagePolicy *json.RawMessage }
			require.NoError(t, json.Unmarshal(denied.Data["node"], &hidden))
			require.Nil(t, hidden.CurrentStage)
			require.Nil(t, hidden.Stages)
			require.Nil(t, hidden.StagePolicy)
		}
		if target == f.space {
			card := f.do(t, f.stranger, `query($id:UUID!){node(id:$id){id ... on Space{stages{id} currentStage{id}}}}`, map[string]any{"id": target})
			require.Empty(t, card.Errors)
			require.JSONEq(t, `{"id":"`+target.String()+`","stages":null,"currentStage":null}`, string(card.Data["node"]))
		}
	}

	unset := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{currentStage{id}}}}`, map[string]any{"id": f.second})
	require.Empty(t, unset.Errors)
	require.JSONEq(t, `{"currentStage":null}`, string(unset.Data["node"]))
}

func TestSpaceStagePolicyOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	const query = `query($id:UUID!){node(id:$id){id ... on Space{stagePolicy{min max protectedFirst}}}}`
	args := map[string]any{"id": f.space}
	node := func(caller uuid.UUID) string {
		t.Helper()
		response := f.do(t, caller, query, args)
		require.Empty(t, response.Errors)
		return string(response.Data["node"])
	}
	withPolicy := func(policy string) string {
		return `{"id":"` + f.space.String() + `","stagePolicy":` + policy + `}`
	}

	require.JSONEq(t, withPolicy("null"), node(f.admin))
	var set uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
	 SELECT $1,id,options->>'instance_name','{"min":2,"max":11,"protected_first":3}'
	 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id`, f.space).Scan(&set))

	// The stage policy is readable even when the stage set has no choices.
	for _, caller := range []uuid.UUID{f.admin, f.member} {
		require.JSONEq(t, withPolicy(`{"min":2,"max":11,"protectedFirst":3}`), node(caller))
	}
	for _, caller := range []uuid.UUID{f.stranger, uuid.Nil} {
		require.JSONEq(t, withPolicy("null"), node(caller))
	}

	_, err := f.pool.Exec(t.Context(), `UPDATE choice_set SET settings='{"max":null}' WHERE id=$1`, set)
	require.NoError(t, err)
	require.JSONEq(t, withPolicy(`{"min":1,"max":null,"protectedFirst":0}`), node(f.member))
	_, err = f.pool.Exec(t.Context(), `UPDATE choice_set SET settings='{}' WHERE id=$1`, set)
	require.NoError(t, err)
	require.JSONEq(t, withPolicy(`{"min":1,"max":8,"protectedFirst":0}`), node(f.member))
}

func TestSubspacePhaseSidebarsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	first, later := sidebarPhases(t, f, f.first)
	for _, resource := range []uuid.UUID{f.space, f.first} { // the subspace as an actor may read its own card
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$1)`, f.first, resource)
		require.NoError(t, err)
	}
	const write = `mutation($owner:UUID!,$id:UUID!,$sidebar:JSON){
 upsertStage(owner:$owner,input:{id:$id,settings:{sidebar:$sidebar}}){id}}`
	set := func(id uuid.UUID, sidebar []string) {
		t.Helper()
		result := f.do(t, f.subAdmin, write, map[string]any{"owner": f.first, "id": id, "sidebar": sidebar})
		require.Empty(t, result.Errors)
	}
	const query = `query($id:UUID!){node(id:$id){... on Space{url settings stages{id settings}}}}`
	check := func(firstID, laterID uuid.UUID, firstList, laterList []string) {
		t.Helper()
		result := f.do(t, f.subAdmin, query, map[string]any{"id": f.first})
		require.Empty(t, result.Errors)
		var node struct {
			URL      string
			Settings struct {
				Sidebar []string `json:"subspace_sidebar"`
			}
			Stages []struct {
				ID       uuid.UUID
				Settings struct {
					Sidebar []string
					Visible bool
				}
			}
		}
		require.NoError(t, json.Unmarshal(result.Data["node"], &node))
		require.Equal(t, firstList, node.Settings.Sidebar)
		// resolving the subspace's url serves the same list
		routed := f.do(t, f.subAdmin, `query($url:String!){resolve(url:$url){node{... on Space{settings}}}}`, map[string]any{"url": node.URL})
		require.Empty(t, routed.Errors)
		var resolved struct {
			Node struct {
				Settings struct {
					Sidebar []string `json:"subspace_sidebar"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(routed.Data["resolve"], &resolved))
		require.Equal(t, firstList, resolved.Node.Settings.Sidebar)
		// the actor card of the subspace itself serves the same list
		actor := app.WithActor(t.Context(), app.ActorContext{Requester: f.first, Effective: f.first})
		card, err := f.store.ReadSubtreePage(actor, app.SubtreeQuery{Viewer: true, Actors: []uuid.UUID{f.first},
			Selection: app.SpaceSelection{ActorFields: []string{"settings"}}}, nil, nil, 1)
		require.NoError(t, err)
		served, err := json.Marshal(card.Headers[f.first].Details.Settings["subspace_sidebar"])
		require.NoError(t, err)
		want, err := json.Marshal(firstList)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(served))
		require.Len(t, node.Stages, 2)
		require.Equal(t, firstID, node.Stages[0].ID)
		require.Equal(t, laterID, node.Stages[1].ID)
		require.Equal(t, firstList, node.Stages[0].Settings.Sidebar)
		require.Equal(t, laterList, node.Stages[1].Settings.Sidebar)
		for _, stage := range node.Stages {
			require.Equal(t, stage.ID == first, stage.Settings.Visible)
		}
	}
	head, tail := []string{"intent", "about"}, []string{"events"}
	set(first, head)
	set(later, tail)
	check(first, later, head, tail)
	set(first, nil)
	check(first, later, nil, tail)
	set(first, []string{"about", "intent"})
	set(later, nil)
	head = []string{"about", "intent"}
	check(first, later, head, nil)
	set(later, []string{})
	check(first, later, head, []string{})
	const writeSpace = `mutation($id:UUID!){updateSpace(id:$id,settings:{subspace_sidebar:["community","about"]}){id}}`
	require.Empty(t, f.do(t, f.subAdmin, writeSpace, map[string]any{"id": f.first}).Errors)
	head = []string{"community", "about"}
	check(first, later, head, []string{})
	const invalid = `mutation($id:UUID!){updateSpace(id:$id,settings:{subspace_sidebar:"about"}){id}}`
	require.NotEmpty(t, f.do(t, f.subAdmin, invalid, map[string]any{"id": f.first}).Errors)
	check(first, later, head, []string{})
	const reorder = `mutation($owner:UUID!,$ids:[UUID!]!){reorderStages(input:{parent:$owner,ids:$ids}){id}}`
	require.Empty(t, f.do(t, f.subAdmin, reorder, map[string]any{"owner": f.first, "ids": []uuid.UUID{later, first}}).Errors)
	check(later, first, head, []string{})
	const deleteFirst = `mutation($id:UUID!){deleteStage(id:$id){... on Space{stages{id settings}}}}`
	result := f.do(t, f.subAdmin, deleteFirst, map[string]any{"id": later})
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"stages":[{"id":"`+first.String()+`","settings":{"sidebar":["community","about"],"visible":true}}]}`, string(result.Data["deleteStage"]))
}

// A subtree page looks the platform up as often for four spaces as for one, whether or not it selects settings, and
// serves a subspace's first-phase sidebar only where it does.
func TestSubtreePagePlatformLookupsDoNotGrowWithItsSpaces(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	first, _ := sidebarPhases(t, f, f.first)
	_, err := f.pool.Exec(t.Context(), `UPDATE choice SET settings=settings||'{"sidebar":["intent","about"]}' WHERE id=$1`, first)
	require.NoError(t, err)
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	require.NoError(t, pgscope.New(f.pool).Read(actor, time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
		_, err := view.Exec(ctx, `SET LOCAL track_functions='all'`)
		require.NoError(t, err)
		calls := func() (n int64) {
			require.NoError(t, view.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions WHERE funcname='platform_id'`).Scan(&n))
			return n
		}
		read := func(depth int32, spaces int, fields []string) (*app.SubtreeListing, int64) {
			before := calls()
			page, err := f.store.BindView(view).ReadSubtreePage(ctx, app.SubtreeQuery{Root: f.space, IncludeRoot: true, RequireRoot: true,
				MaxDepth: depth, Types: []string{"space"}, Selection: app.SpaceSelection{Fields: fields}}, nil, nil, 10)
			require.NoError(t, err)
			require.Len(t, page.Rows, spaces)
			return page, calls() - before
		}
		read(0, 1, []string{}) // planning may look the platform up once
		for _, fields := range [][]string{{}, {"settings"}} {
			_, one := read(0, 1, fields)
			page, four := read(1, 4, fields)
			require.Equal(t, one, four, "platform lookups selecting %v", fields)
			settings := page.Headers[f.first].Details.Settings
			if len(fields) == 0 {
				require.Empty(t, settings)
				continue
			}
			sidebar, err := json.Marshal(settings["subspace_sidebar"])
			require.NoError(t, err)
			require.JSONEq(t, `["intent","about"]`, string(sidebar))
		}
		return nil
	}))
}

func TestRootTemplatePhaseSidebarsFollowThePhaseOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	var body uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='space'`, f.rootTemplate).Scan(&body))
	first, later := sidebarPhases(t, f, body)
	const write = `mutation($owner:UUID!,$id:UUID!,$sidebar:JSON){upsertStage(owner:$owner,input:{id:$id,settings:{sidebar:$sidebar}}){id}}`
	for id, sidebar := range map[uuid.UUID][]string{first: {"intent"}, later: {"events"}} {
		result := f.do(t, f.admin, write, map[string]any{"owner": body, "id": id, "sidebar": sidebar})
		require.Empty(t, result.Errors)
	}
	const reorder = `mutation($owner:UUID!,$ids:[UUID!]!){reorderStages(input:{parent:$owner,ids:$ids}){id}}`
	require.Empty(t, f.do(t, f.admin, reorder, map[string]any{"owner": body, "ids": []uuid.UUID{later, first}}).Errors)
	var order []uuid.UUID
	var lists []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(c.id ORDER BY sort_order), array_agg(c.settings->'sidebar' ORDER BY sort_order)::text[]
 FROM choice c WHERE c.id=ANY($1)`, []uuid.UUID{first, later}).Scan(&order, &lists))
	require.Equal(t, []uuid.UUID{later, first}, order)
	require.Equal(t, []string{`["events"]`, `["intent"]`}, lists)
}

func sidebarPhases(t *testing.T, f *spaceWritesFixture, owner uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	var ids []uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH cs AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id), phases AS (
 INSERT INTO choice(choice_set_id,value,sort_order,settings)
 SELECT cs.id,p.value,p.rank,p.settings::jsonb FROM cs CROSS JOIN (VALUES
 ('First phase',0,'{"visible":true}'),('Later phase',1,'{"visible":false}')) p(value,rank,settings)
 RETURNING id,sort_order) SELECT array_agg(id ORDER BY sort_order) FROM phases`, owner).Scan(&ids))
	return ids[0], ids[1]
}

// A direct sidebar edit patches the first phase of a subspace's own stage set in one statement, and writes nothing for a
// space that is no subspace.
func TestPatchFirstSubspaceStagePicksTheFirstPhaseInTheStatement(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	first, later := sidebarPhases(t, f, f.first)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.subAdmin, Effective: f.subAdmin})
	patch := func(owner uuid.UUID) (patched bool) {
		t.Helper()
		require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) (err error) {
			patched, err = tx.Stages().PatchFirstSubspaceStage(ctx, owner, json.RawMessage(`{"sidebar":["intent"]}`))
			return err
		}))
		return patched
	}
	sidebar := func(id uuid.UUID) (value string) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(settings->>'sidebar','none') FROM choice WHERE id=$1`, id).Scan(&value))
		return value
	}
	require.True(t, patch(f.first))
	require.Equal(t, `["intent"]`, sidebar(first))
	require.Equal(t, "none", sidebar(later))
	_, err := f.pool.Exec(t.Context(), `UPDATE choice SET sort_order=sort_order*-1 WHERE id IN ($1,$2)`, first, later)
	require.NoError(t, err)
	require.True(t, patch(f.first))
	require.Equal(t, `["intent"]`, sidebar(later), "the phase that is first now takes it")
	require.False(t, patch(f.space), "a top-level space has no subspace stage to patch")
	require.False(t, patch(f.second), "a subspace with no phases has none either")
}
