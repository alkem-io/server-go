package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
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
