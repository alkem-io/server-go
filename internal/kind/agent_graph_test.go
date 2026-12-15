package kind

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func contributorGraphSchemas(t *testing.T) *Schemas {
	t.Helper()
	raw, err := os.ReadFile("../../db/seed/types/entity_type_config.tsv")
	require.NoError(t, err)
	var schema json.RawMessage
	lines := strings.Split(string(raw), "\n")
	headers := strings.Split(lines[0], "\t")
	options := -1
	for i, name := range headers {
		if name == "options" {
			options = i
		}
	}
	require.NotEqual(t, -1, options)
	for _, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) <= options || cols[1] != "service_actor" {
			continue
		}
		var config struct {
			AgentKinds map[string]struct {
				ConfigRead struct {
					Schema json.RawMessage `json:"value_schema"`
				} `json:"config_read"`
			} `json:"agent_kinds"`
		}
		require.NoError(t, json.Unmarshal([]byte(cols[options]), &config))
		schema = config.AgentKinds["vc"].ConfigRead.Schema
	}
	require.NotEmpty(t, schema)
	schemas, err := CompileSchemas(map[string][]byte{"agent/config": schema})
	require.NoError(t, err)
	return schemas
}

func TestContributorWorkshopGraphSchema(t *testing.T) {
	schemas := contributorGraphSchemas(t)
	graph, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	validate := func(graph json.RawMessage) error {
		raw, err := json.Marshal(map[string]any{"prompt_graph": graph})
		require.NoError(t, err)
		return schemas.Validate("agent", "config", raw)
	}
	require.NoError(t, validate(graph))
	require.NoError(t, validate(json.RawMessage(`{"nodes":[{"name":"legacy","system":true,"prompt":"Guide"}],"edges":[{"from":"legacy","to":null}]}`)))
	for _, invalid := range []string{
		`{"unexpected":true}`, `{"nodes":[{"name":"broken"}]}`,
		strings.Replace(string(graph), "{bok_id}-knowledge", "another-private-collection", 1),
		strings.Replace(string(graph), `"type": "retrieve"`, `"type": "execute"`, 1),
		strings.Replace(string(graph), `"on": "complete"`, `"unexpected": "complete"`, 1),
	} {
		require.Error(t, validate(json.RawMessage(invalid)), invalid)
	}
}

func TestContributorTypedGraphRetrievalBounds(t *testing.T) {
	schemas := contributorGraphSchemas(t)
	workshop, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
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
				{"omitted", nil, true},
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
				t.Run(field.name+"/"+nodeName+"/"+tc.name, func(t *testing.T) {
					var graph map[string]any
					require.NoError(t, json.Unmarshal(workshop, &graph))
					for _, raw := range graph["nodes"].([]any) {
						node := raw.(map[string]any)
						if node["name"] == nodeName {
							node[field.name] = tc.value
							if tc.name == "omitted" {
								delete(node, field.name)
							}
						}
					}
					config, err := json.Marshal(map[string]any{"prompt_graph": graph})
					require.NoError(t, err)
					err = schemas.Validate("agent", "config", config)
					if tc.valid {
						require.NoError(t, err)
					} else {
						require.Error(t, err)
					}
				})
			}
		}
	}
}

func TestContributorTypedGraphSizeBounds(t *testing.T) {
	schemas := contributorGraphSchemas(t)
	for _, tc := range []struct {
		nodes, edges int
		valid        bool
	}{
		{50, 100, true},
		{51, 100, false},
		{50, 101, false},
	} {
		t.Run(fmt.Sprintf("%d nodes %d edges", tc.nodes, tc.edges), func(t *testing.T) {
			nodes := make([]any, tc.nodes)
			for i := range nodes {
				nodes[i] = map[string]any{"name": fmt.Sprintf("node_%d", i), "type": "echo", "source": "question"}
			}
			edges := []any{map[string]any{"from": "START", "to": "node_0"}}
			for i := range nodes {
				next := "END"
				if i+1 < len(nodes) {
					next = fmt.Sprintf("node_%d", i+1)
				}
				edges = append(edges, map[string]any{"from": fmt.Sprintf("node_%d", i), "to": next})
			}
			for from := 0; len(edges) < tc.edges; from++ {
				for to := from + 2; to < len(nodes) && len(edges) < tc.edges; to++ {
					edges = append(edges, map[string]any{"from": fmt.Sprintf("node_%d", from), "to": fmt.Sprintf("node_%d", to)})
				}
			}
			config, err := json.Marshal(map[string]any{"prompt_graph": map[string]any{
				"state": map[string]any{"type": "object", "properties": map[string]any{"question": map[string]any{"type": "string"}}},
				"nodes": nodes, "edges": edges,
			}})
			require.NoError(t, err)
			err = schemas.Validate("agent", "config", config)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
