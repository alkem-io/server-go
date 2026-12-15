package main

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type contributorGraphCase struct {
	name  string
	graph json.RawMessage
	valid bool
}

func TestContributorTypedGraphRetrievalBoundsOverHTTP(t *testing.T) {
	workshop, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	cases := []contributorGraphCase{{"public workshop", workshop, true}}
	for _, field := range []struct {
		name     string
		min, max int
	}{
		{"n_results", 1, 50},
		{"max_context_chars", 1000, 120000},
	} {
		for _, nodeName := range []string{"retrieve_refine", "retrieve_generate"} {
			for _, tc := range []struct {
				name  string
				value any
				valid bool
			}{
				{"minimum", field.min, true},
				{"maximum", field.max, true},
				{"below minimum", field.min - 1, false},
				{"above maximum", field.max + 1, false},
				{"boolean true", true, false},
				{"boolean false", false, false},
				{"string", fmt.Sprint(field.min), false},
				{"null", nil, false},
				{"fraction", float64(field.min) + 0.5, false},
			} {
				var graph map[string]any
				require.NoError(t, json.Unmarshal(workshop, &graph))
				for _, raw := range graph["nodes"].([]any) {
					node := raw.(map[string]any)
					if node["name"] == nodeName {
						node[field.name] = tc.value
					}
				}
				raw, err := json.Marshal(graph)
				require.NoError(t, err)
				cases = append(cases, contributorGraphCase{field.name + "/" + nodeName + "/" + tc.name, raw, tc.valid})
			}
		}
	}
	var omitted map[string]any
	require.NoError(t, json.Unmarshal(workshop, &omitted))
	for _, raw := range omitted["nodes"].([]any) {
		node := raw.(map[string]any)
		if node["type"] == "retrieve" {
			delete(node, "n_results")
			delete(node, "max_context_chars")
		}
	}
	raw, err := json.Marshal(omitted)
	require.NoError(t, err)
	cases = append(cases, contributorGraphCase{"worker defaults", raw, true})
	checkContributorGraphsOverHTTP(t, cases)
}

func TestContributorTypedGraphSizeBoundsOverHTTP(t *testing.T) {
	cases := make([]contributorGraphCase, 0, 3)
	for _, size := range []struct {
		nodes, edges int
		valid        bool
	}{
		{50, 100, true},
		{51, 100, false},
		{50, 101, false},
	} {
		nodes := make([]any, size.nodes)
		edges := []any{map[string]any{"from": "START", "to": "node_0"}}
		for i := range nodes {
			nodes[i] = map[string]any{"name": fmt.Sprintf("node_%d", i), "type": "echo", "source": "question"}
			next := "END"
			if i+1 < len(nodes) {
				next = fmt.Sprintf("node_%d", i+1)
			}
			edges = append(edges, map[string]any{"from": fmt.Sprintf("node_%d", i), "to": next})
		}
		for from := 0; len(edges) < size.edges; from++ {
			for to := from + 2; to < len(nodes) && len(edges) < size.edges; to++ {
				edges = append(edges, map[string]any{"from": fmt.Sprintf("node_%d", from), "to": fmt.Sprintf("node_%d", to)})
			}
		}
		raw, err := json.Marshal(map[string]any{
			"state": map[string]any{"type": "object", "properties": map[string]any{"question": map[string]any{"type": "string"}}},
			"nodes": nodes, "edges": edges,
		})
		require.NoError(t, err)
		cases = append(cases, contributorGraphCase{fmt.Sprintf("%d nodes %d edges", size.nodes, size.edges), raw, size.valid})
	}

	checkContributorGraphsOverHTTP(t, cases)
}

func checkContributorGraphsOverHTTP(t *testing.T, cases []contributorGraphCase) {
	t.Helper()
	workshop, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	f, account := contributorWriteFixture(t, len(cases)+1)
	var created struct {
		CreateAgent struct{ Node struct{ ID uuid.UUID } }
	}
	config := map[string]any{"model": "gpt-5.4-mini", "prompts": []string{"Keep the saved instructions"}, "prompt_graph": json.RawMessage(workshop)}
	variables := contributorInput(account, "Working workshop", map[string]any{"engine": "libra-flow", "knowledge_source": "none", "config": config})
	require.Empty(t, f.call(t, f.admin, createContributorDocument, variables, &created))
	working := created.CreateAgent.Node.ID
	const update = `mutation($id:UUID!,$config:JSON!){updateAgent(id:$id,config:$config){id config}}`
	read := func(id uuid.UUID) json.RawMessage {
		t.Helper()
		var stored json.RawMessage
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.config FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, id).Scan(&stored))
		return stored
	}
	count := func() int {
		t.Helper()
		var n int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='virtual_contributor'`, account).Scan(&n))
		return n
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := count()
			input := contributorInput(account, "Boundary workshop", map[string]any{
				"engine": "libra-flow", "knowledge_source": "none", "config": map[string]any{"prompt_graph": tc.graph},
			})
			codes := f.call(t, f.admin, createContributorDocument, input, &created)
			if tc.valid {
				require.Empty(t, codes)
				require.Equal(t, before+1, count())
				require.JSONEq(t, `{"prompt_graph":`+string(tc.graph)+`}`, string(read(created.CreateAgent.Node.ID)))
			} else {
				require.Equal(t, []string{"VALIDATION"}, codes)
				require.Equal(t, before, count(), "failed create must roll back")
			}

			require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": working, "config": config}, new(any)))
			previous := read(working)
			var reply struct {
				UpdateAgent struct{ Config json.RawMessage }
			}
			codes = f.call(t, f.admin, update, map[string]any{"id": working, "config": map[string]any{"prompt_graph": tc.graph}}, &reply)
			if tc.valid {
				require.Empty(t, codes)
				want, err := json.Marshal(map[string]any{"model": config["model"], "prompts": config["prompts"], "prompt_graph": tc.graph})
				require.NoError(t, err)
				require.JSONEq(t, string(want), string(reply.UpdateAgent.Config))
				require.JSONEq(t, string(want), string(read(working)), "edit replaces the entire graph and preserves other config")
			} else {
				require.Equal(t, []string{"VALIDATION"}, codes)
				require.JSONEq(t, string(previous), string(read(working)), "failed edit must preserve the working configuration")
			}
		})
	}
}
