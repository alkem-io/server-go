package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCorePost34SeparatesBoardCardsAndSubmissions(t *testing.T) {
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	question := uuid.New()
	board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Board with private feedback",
		map[string]any{
			"board_framing":          "form",
			"allowed_response_types": []string{"task"},
			"response_defaults": map[string]any{"questions": []any{map[string]any{
				"id": question, "prompt": "What should we improve?", "type": "short_text", "required": true,
			}}},
			"response_policy": map[string]any{"read": "own", "ordinary": map[string]any{"accept_new": true}},
		}, nil))
	require.Empty(t, codes)
	var cards []uuid.UUID
	// Ties across two columns exercise the flat (sort_order,id) API ordering.
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH inserted AS (
  INSERT INTO post(id,content_kind,stage_id,sort_order)
  SELECT create_entity_with_profile('post',$1,NULL,'Fixture card',p_created_by=>$2),'task',c.id,n%2
  FROM choice c JOIN choice_set s ON s.id=c.choice_set_id CROSS JOIN generate_series(1,4) n
  WHERE s.owner_entity_id=$1 AND c.value IN ('To Do','In Progress')
  RETURNING id,sort_order
 )
 SELECT array_agg(id ORDER BY sort_order,id) FROM inserted`, board, f.member).Scan(&cards))
	require.Len(t, cards, 8)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{
		map[string]any{"questionID": question, "text": "Private fixture answer"},
	}}}
	submitted, codes := postControlsCreate(t, f, f.member, board, answer)
	require.Empty(t, codes)

	const body = `id responseKind allowedResponseTypes
   responseCount answerCount:responseCount(channel:SUBMISSIONS)
   content { ... on TaskBoardContent {
     framingKind framing { ... on FormContent { myResponseCount } }
     tasks { id }
   } }
   responses(first:$first,after:$after) { totalCount edges{node{id}} pageInfo{endCursor hasNextPage} }
   answers:responses(channel:SUBMISSIONS) { totalCount edges{node{id}} }`
	const query = `query($id:UUID!,$first:Int,$after:String){post(id:$id){` + body + `}}`
	type connection struct {
		TotalCount int
		Edges      []struct{ Node struct{ ID uuid.UUID } }
		PageInfo   struct {
			EndCursor   string
			HasNextPage bool
		}
	}
	type reply struct {
		ResponseKind               string
		AllowedResponseTypes       []string
		ResponseCount, AnswerCount int
		Responses, Answers         connection
		Content                    struct {
			FramingKind string
			Framing     struct{ MyResponseCount int }
			Tasks       []struct{ ID uuid.UUID }
		}
	}
	read := func(document string, actor uuid.UUID, vars map[string]any) reply {
		t.Helper()
		var got struct{ Post, Node reply }
		require.Empty(t, f.call(t, actor, document, vars, &got))
		if got.Post.Content.FramingKind != "" {
			return got.Post
		}
		return got.Node
	}
	for _, page := range []struct {
		vars map[string]any
		size int
	}{
		{map[string]any{"id": board}, 3},
		{map[string]any{"id": board, "first": nil}, 3},
		{map[string]any{"id": board, "first": 4}, 4},
		{map[string]any{"id": board, "first": 6}, 6},
	} {
		got := read(query, f.member, page.vars)
		require.Equal(t, "task", got.ResponseKind)
		require.Equal(t, []string{"task"}, got.AllowedResponseTypes)
		require.Equal(t, "form", got.Content.FramingKind)
		require.Equal(t, 1, got.Content.Framing.MyResponseCount)
		require.Equal(t, len(cards), got.ResponseCount)
		require.Equal(t, len(cards), got.Responses.TotalCount)
		require.Len(t, got.Responses.Edges, page.size)
		require.True(t, got.Responses.PageInfo.HasNextPage)
		for i, edge := range got.Responses.Edges {
			require.Equal(t, cards[i], edge.Node.ID)
		}
		require.Len(t, got.Content.Tasks, len(cards))
		for i, item := range got.Content.Tasks {
			require.Equal(t, cards[i], item.ID)
		}
		require.Equal(t, 1, got.AnswerCount)
		require.Equal(t, 1, got.Answers.TotalCount)
		require.Len(t, got.Answers.Edges, 1)
		require.Equal(t, submitted, got.Answers.Edges[0].Node.ID)
	}
	for _, channel := range []string{"ORDINARY", "SUBMISSIONS"} {
		var rejected json.RawMessage
		document := `query($id:UUID!){post(id:$id){responses(first:0,channel:` + channel + `){totalCount}}}`
		require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, document, map[string]any{"id": board}, &rejected), channel)
	}
	first := read(query, f.member, map[string]any{"id": board})
	vars := map[string]any{"id": board, "after": first.Responses.PageInfo.EndCursor}
	explicit := `query($id:UUID!,$first:Int,$after:String){post(id:$id){` +
		strings.Replace(body, "responses(first:$first", "responses(channel:ORDINARY,first:$first", 1) + `}}`
	next := read(explicit, f.member, vars)
	require.Equal(t, cards[3], next.Responses.Edges[0].Node.ID)
	var refused json.RawMessage
	require.NotEmpty(t, f.call(t, f.member,
		`query($id:UUID!,$after:String){post(id:$id){responses(after:$after,channel:SUBMISSIONS){totalCount}}}`, vars, &refused))

	// The node path and direct detail agree on form framing and both channels.
	byNode := read(`query($id:UUID!,$first:Int,$after:String){node(id:$id){... on Post{`+body+`}}}`, f.member, map[string]any{"id": board})
	require.Equal(t, first, byNode)
	hidden := read(query, f.admin, map[string]any{"id": board})
	require.Equal(t, len(cards), hidden.ResponseCount)
	require.Zero(t, hidden.AnswerCount)
	require.Zero(t, hidden.Answers.TotalCount)
	require.Empty(t, hidden.Answers.Edges)
	const feed = `query($space:UUID!){
  spacePosts(space:$space,kinds:["task_board"]){
   edges{node{
    id content{... on TaskBoardContent{framingKind tasks{id}}}
    preview:responses(first:6,channel:ORDINARY){totalCount edges{node{id}}}
    linkPreview:responses(first:4,channel:ORDINARY){totalCount edges{node{id}}}
   }}
  }
 }`
	var feedResult struct {
		Errors []json.RawMessage
		Data   struct {
			SpacePosts struct {
				Edges []struct {
					Node struct {
						ID      uuid.UUID
						Content struct {
							FramingKind string
							Tasks       []struct{ ID uuid.UUID }
						}
						Preview, LinkPreview connection
					}
				}
			}
		}
		Extensions struct{ SQLQueries int }
	}
	response := f.graphql(t, t.Context(), f.member, feed, map[string]any{"space": f.space})
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &feedResult))
	require.Empty(t, feedResult.Errors)
	require.Positive(t, feedResult.Extensions.SQLQueries)
	require.LessOrEqual(t, feedResult.Extensions.SQLQueries, 6)
	require.Len(t, feedResult.Data.SpacePosts.Edges, 1)
	listed := feedResult.Data.SpacePosts.Edges[0].Node
	require.Equal(t, board, listed.ID)
	require.Equal(t, "form", listed.Content.FramingKind)
	require.Len(t, listed.Content.Tasks, len(cards))
	require.Equal(t, len(cards), listed.Preview.TotalCount)
	require.Equal(t, len(cards), listed.LinkPreview.TotalCount)
	require.Len(t, listed.Preview.Edges, 6)
	require.Len(t, listed.LinkPreview.Edges, 4)
}

func TestPostCanSkipsUnselectedBoardChildren(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("task_board", "Four-card board", map[string]any{"allowed_response_types": []string{"task"}}, nil))
	require.Empty(t, codes)
	var result struct {
		Post struct {
			Can     struct{ Privileges []string }
			Content struct{ Tasks []struct{ ID uuid.UUID } }
		}
	}
	vars := map[string]any{"id": board}
	postRows := func() int64 {
		_, err := f.serving.Exec(t.Context(), `SELECT pg_stat_force_next_flush()`)
		require.NoError(t, err)
		var count int64
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT seq_tup_read+idx_tup_fetch
 FROM pg_stat_user_tables WHERE relname='post'`).Scan(&count))
		return count
	}
	read := func(selection string) int64 {
		before := postRows()
		require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+selection+`}}`, vars, &result))
		return postRows() - before
	}

	const can = "id can{privileges}"
	empty := read(can)
	require.Contains(t, result.Post.Can.Privileges, "READ")
	inserted, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,stage_id,sort_order)
 SELECT create_entity_with_profile('post',$1,NULL,'Fixture card',p_created_by=>$2),'task',c.id,n
 FROM choice c JOIN choice_set s ON s.id=c.choice_set_id CROSS JOIN generate_series(1,4) n
 WHERE s.owner_entity_id=$1 AND c.value='To Do'`, board, f.admin)
	require.NoError(t, err)
	require.EqualValues(t, 4, inserted.RowsAffected())
	full := read(can)
	require.Contains(t, result.Post.Can.Privileges, "READ")
	require.Equal(t, empty, full, "zero post lookups for the four unselected cards")

	require.Greater(t, read("content{... on TaskBoardContent{tasks{id}}}"), full)
	require.Len(t, result.Post.Content.Tasks, 4)
}
