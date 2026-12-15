package app

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestMergeContributorGraphReplacesCompleteValue(t *testing.T) {
	graph, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	var patch map[string]any
	require.NoError(t, json.Unmarshal(append(append([]byte(`{"prompt_graph":`), graph...), '}'), &patch))
	saved := map[string]any{"prompt_graph": map[string]any{"start": "old", "end": "old", "nodes": []any{map[string]any{"name": "old", "system": "old"}}}, "external": map[string]any{"secret_id": "preserved"}}
	mergeConfigObject(saved, patch)
	raw, err := json.Marshal(saved["prompt_graph"])
	require.NoError(t, err)
	require.JSONEq(t, string(graph), string(raw))
	require.Equal(t, map[string]any{"secret_id": "preserved"}, saved["external"])
}

func TestMergeContributorLegacyGraphPatchPreservesOmittedFields(t *testing.T) {
	for _, patch := range []string{
		`{"start":"second"}`,
		`{"edges":[{"from":"first","to":"second"}]}`,
	} {
		t.Run(patch, func(t *testing.T) {
			var saved, change map[string]any
			require.NoError(t, json.Unmarshal([]byte(`{"prompt_graph":{"start":"first","end":"second","nodes":[{"name":"first","system":true},{"name":"second","system":false}],"state":{"type":"object"}}}`), &saved))
			require.NoError(t, json.Unmarshal([]byte(`{"prompt_graph":`+patch+`}`), &change))
			mergeConfigObject(saved, change)
			graph := saved["prompt_graph"].(map[string]any)
			require.Len(t, graph["nodes"], 2)
			require.Equal(t, "second", graph["end"])
			require.Equal(t, map[string]any{"type": "object"}, graph["state"])
			for key, value := range change["prompt_graph"].(map[string]any) {
				require.Equal(t, value, graph[key])
			}
		})
	}
}

type graphConfigTx struct{ CreationTx }

func (graphConfigTx) AgentSecretPaths(context.Context, string) ([]AgentSecretPath, error) {
	return nil, nil
}

func TestContributorGraphFormatTransitions(t *testing.T) {
	rows, err := os.ReadFile("../../db/seed/types/entity_type_config.tsv")
	require.NoError(t, err)
	lines := strings.Split(string(rows), "\n")
	options := -1
	for i, name := range strings.Split(lines[0], "\t") {
		if name == "options" {
			options = i
		}
	}
	require.NotEqual(t, -1, options)
	var policy json.RawMessage
	for _, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) <= options || cols[1] != "service_actor" {
			continue
		}
		var config struct {
			AgentKinds map[string]struct {
				Policy json.RawMessage `json:"config_read"`
			} `json:"agent_kinds"`
		}
		require.NoError(t, json.Unmarshal([]byte(cols[options]), &config))
		policy = config.AgentKinds["vc"].Policy
	}
	require.NotEmpty(t, policy)
	workshop, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	legacy := `{"start":"old","end":"old","nodes":[{"name":"old","system":true,"prompt":"Guide"}],"edges":[{"from":"old","to":null}]}`
	for _, tc := range []struct {
		name, saved, patch, want string
		invalid                  bool
	}{
		{name: "legacy to workshop", saved: legacy, patch: string(workshop), want: string(workshop)},
		{name: "workshop to legacy", saved: string(workshop), patch: legacy, want: legacy},
		{name: "workshop to legacy with null edges", saved: string(workshop), patch: `{"nodes":[{"name":"old","system":true}],"edges":null}`, want: `{"nodes":[{"name":"old","system":true}],"edges":null}`},
		{name: "partial incompatible transition", saved: string(workshop), patch: `{"start":"old"}`, invalid: true},
		{name: "partial legacy update", saved: legacy, patch: `{"start":"new"}`, want: strings.Replace(legacy, `"start":"old"`, `"start":"new"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			persona := AgentPersona{Kind: "vc", Policy: policy, Config: json.RawMessage(`{"prompt_graph":` + tc.saved + `}`)}
			result, err := (Creation{}).agentConfigPatch(t.Context(), graphConfigTx{}, persona, json.RawMessage(`{"prompt_graph":`+tc.patch+`}`))
			if tc.invalid {
				require.ErrorIs(t, err, domain.ErrInvalid)
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, `{"prompt_graph":`+tc.want+`}`, string(result))
		})
	}
}
