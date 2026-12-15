package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestContributorProfileDetailsOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	var agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph(
	 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Profile contributor',
	 'expert','{}','owned',p_created_by=>$1)->>'agent_id')::uuid`, f.admin).Scan(&agent))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
	 SELECT $1,id,'admin' FROM entity WHERE parent_id=$1 AND entity_type='account' ON CONFLICT DO NOTHING`, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,id,'"Source description"',$2 FROM attribute_type WHERE namespace='core' AND name='knowledge_description'`, agent, f.admin)
	require.NoError(t, err)

	const document = `query($id:UUID!){node(id:$id){... on Agent {
	 engine{name displayName} modelCard{aiEngine{name} monitoring{isUsageMonitoredByAlkemio}}
	 knowledgeDescription knowledgeKind memberships{space{id}}
	}}}`
	type profile struct {
		Engine               *struct{ Name, DisplayName string }
		ModelCard            *struct{ AIEngine *struct{ Name string } }
		KnowledgeDescription *string
		KnowledgeKind        *string
	}
	read := func(actor uuid.UUID) *profile {
		t.Helper()
		var reply struct{ Node *profile }
		require.Empty(t, f.call(t, actor, document, map[string]any{"id": agent}, &reply))
		return reply.Node
	}
	owner := read(f.admin)
	require.NotNil(t, owner)
	require.NotNil(t, owner.Engine)
	require.Equal(t, "expert", owner.Engine.Name)
	require.NotEmpty(t, owner.Engine.DisplayName)
	require.NotNil(t, owner.ModelCard)
	require.NotNil(t, owner.ModelCard.AIEngine)
	require.Equal(t, "expert", owner.ModelCard.AIEngine.Name)
	require.Equal(t, new("Source description"), owner.KnowledgeDescription)
	require.Equal(t, new("knowledge_base"), owner.KnowledgeKind)

	for _, viewer := range []uuid.UUID{entity.AnonymousActorID, f.outsider} {
		if result := read(viewer); result != nil {
			require.Equal(t, profile{}, *result)
		}
	}

	// The identity operation still uses its ordinary point read and serves the same node.
	var identity struct{ Node struct{ ID uuid.UUID } }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": agent}, &identity))
	require.Equal(t, agent, identity.Node.ID)

	const configure = `mutation($id:UUID!){setSettings(id:$id,namespace:"core",name:"vc_platform_settings",
	 value:{prompt_graph_editing_enabled:true}){id}}`
	vars := map[string]any{"id": agent}
	require.Contains(t, f.call(t, f.admin, configure, vars, new(any)), "FORBIDDEN")
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, f.admin)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, configure, vars, new(any)))
	var enabled bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (v.value->>'prompt_graph_editing_enabled')::boolean
	 FROM entity_attribute v JOIN attribute_type t ON t.id=v.attribute_type_id
	 WHERE v.entity_id=$1 AND t.namespace='core' AND t.name='vc_platform_settings'`, agent).Scan(&enabled))
	require.True(t, enabled)
	var settings struct {
		Node struct{ Settings map[string]bool }
	}
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Agent{settings}}}`, vars, &settings))
	require.True(t, settings.Node.Settings["prompt_graph_editing_enabled"])
}

func contributorWriteFixture(t *testing.T, seats int) (*documentFixture, uuid.UUID) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	f := newDocumentFixture(t)
	ctx := t.Context()
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	_, err := f.pool.Exec(ctx, `WITH plan AS (
	 INSERT INTO license_plan(name,scope,tier) VALUES('Contributor witness','account','feature') RETURNING id
	), capacity AS (
	 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'account-virtual-contributor',$3 FROM plan
	) INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by) SELECT id,$1,$2 FROM plan`, account, f.admin, seats)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, f.admin, account)
	require.NoError(t, err)
	return f, account
}

const createContributorDocument = `mutation($account:UUID!,$blueprint:JSON!){createAgent(account:$account,blueprint:$blueprint){node{id ... on Agent{url}}}}`

func contributorInput(account uuid.UUID, name string, data map[string]any) map[string]any {
	return map[string]any{"account": account, "blueprint": map[string]any{"v": 1, "root": "agent", "nodes": []any{map[string]any{
		"key": "agent", "type": "virtual_contributor", "profile": map[string]any{"display_name": name, "tagline": "Test tagline"}, "data": data,
	}}}}
}

func TestCreateAndUpdateAgentOverHTTP(t *testing.T) {
	f, account := contributorWriteFixture(t, 4)
	ctx := t.Context()
	const create = createContributorDocument
	vars := func(name string, data map[string]any) map[string]any {
		return contributorInput(account, name, data)
	}
	type created struct {
		CreateAgent struct {
			Node struct {
				ID  uuid.UUID
				URL string
			}
		}
	}
	var result created
	external := vars("External contributor", map[string]any{"engine": "openai-assistant", "knowledge_source": "none", "config": map[string]any{
		"external": map[string]any{"assistant_id": "fixture-assistant", "api_key": "synthetic-first"},
	}})
	require.NotEmpty(t, f.call(t, f.outsider, create, external, &result))
	require.Empty(t, f.call(t, f.admin, create, external, &result))
	id := result.CreateAgent.Node.ID
	require.NotEqual(t, uuid.Nil, id)
	require.NotEmpty(t, result.CreateAgent.Node.URL)

	keyring, err := config.LoadSecretBox()
	require.NoError(t, err)
	readSecret := func() (uuid.UUID, []byte, bool) {
		t.Helper()
		var secret uuid.UUID
		var encrypted []byte
		var rotated bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT s.id,s.ciphertext,s.rotated_at IS NOT NULL
		 FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id JOIN secret s ON s.owner_entity_id=p.id
		 WHERE a.id=$1 AND s.id=(p.config#>>'{external,secret_id}')::uuid`, id).Scan(&secret, &encrypted, &rotated))
		value, err := secretbox.Open(keyring.Keys, secret, encrypted)
		require.NoError(t, err)
		return secret, value, rotated
	}
	secret, first, _ := readSecret()
	require.Equal(t, "synthetic-first", string(first))
	const update = `mutation($id:UUID!,$config:JSON,$knowledge:UUID,$listed:Boolean){
	 updateAgent(id:$id,config:$config,knowledge:$knowledge,listed:$listed){id listed config knowledgeKind knowledge{id}}}`
	changes := map[string]any{"id": id, "config": map[string]any{"prompts": []string{"A fixture prompt"}, "external": map[string]any{"api_key": "synthetic-next"}}, "listed": false, "knowledge": f.space}
	var updated struct {
		UpdateAgent struct {
			Listed        bool
			Config        json.RawMessage
			KnowledgeKind string
			Knowledge     struct{ ID uuid.UUID }
		}
	}
	require.NotEmpty(t, f.call(t, f.outsider, update, changes, &updated))
	require.Empty(t, f.call(t, f.admin, update, changes, &updated))
	require.False(t, updated.UpdateAgent.Listed)
	require.Equal(t, f.space, updated.UpdateAgent.Knowledge.ID)
	require.Equal(t, "space", updated.UpdateAgent.KnowledgeKind)
	require.JSONEq(t, `{"external":{"assistant_id":"fixture-assistant"},"prompts":["A fixture prompt"]}`, string(updated.UpdateAgent.Config))
	rotatedID, next, rotated := readSecret()
	require.Equal(t, secret, rotatedID)
	require.True(t, rotated)
	require.Equal(t, "synthetic-next", string(next))
	require.Contains(t, f.call(t, f.admin, update, map[string]any{"id": id, "config": map[string]any{"external": map[string]any{"secret_id": secret}}}, &updated), "VALIDATION")

	owned := vars("Owned contributor", map[string]any{"engine": "expert", "knowledge_source": "owned",
		"posts":           []any{postControlsBlueprint("text", "Initial knowledge", map[string]any{"comments_enabled": false}, nil)},
		"link_collection": map[string]any{"title": "Initial links", "links": []any{map[string]any{"title": "Guide", "uri": "https://example.test/guide"}}},
	})
	require.Empty(t, f.call(t, f.admin, create, owned, &result))
	var posts, links int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(DISTINCT p.id),count(l.id) FROM entity kb
	 JOIN entity p ON p.parent_id=kb.id AND p.entity_type='post'
	 LEFT JOIN entity response ON response.parent_id=p.id AND response.entity_type='post'
	 LEFT JOIN link l ON l.owner_entity_id=response.id AND l.uri='https://example.test/guide'
	 WHERE kb.parent_id=$1 AND kb.entity_type='knowledge_base'`, result.CreateAgent.Node.ID).Scan(&posts, &links))
	require.Equal(t, 2, posts)
	require.Equal(t, 1, links)
	ownedID := result.CreateAgent.Node.ID
	const visible = `query($id:UUID!){node(id:$id){... on Agent{knowledgeContentsVisible}}}`
	const changeVisible = `mutation($id:UUID!,$visible:Boolean!){updateAgent(id:$id,knowledgeContentsVisible:$visible){knowledgeContentsVisible}}`
	readVisibility := func(actor, id uuid.UUID) *bool {
		t.Helper()
		ctx := app.WithRequestLogger(t.Context(), zaptest.NewLogger(t))
		answer := f.graphql(t, ctx, actor, visible, map[string]any{"id": id})
		var result struct {
			Errors []json.RawMessage
			Data   struct {
				Node struct{ KnowledgeContentsVisible *bool }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Body.Bytes(), &result))
		require.Empty(t, result.Errors, answer.Body.String())
		return result.Data.Node.KnowledgeContentsVisible
	}
	require.Equal(t, new(false), readVisibility(f.admin, ownedID))
	require.Nil(t, readVisibility(f.outsider, ownedID))
	for _, value := range []bool{true, false} {
		input := map[string]any{"id": ownedID, "visible": value}
		var result struct {
			UpdateAgent struct{ KnowledgeContentsVisible *bool }
		}
		require.NotEmpty(t, f.call(t, f.outsider, changeVisible, input, &result))
		require.Empty(t, f.call(t, f.admin, changeVisible, input, &result))
		require.Equal(t, &value, result.UpdateAgent.KnowledgeContentsVisible)
		require.Equal(t, &value, readVisibility(f.admin, ownedID))
	}
	require.Empty(t, f.call(t, f.admin, create, vars("Space contributor", map[string]any{"engine": "expert", "knowledge_source": "space", "knowledge": f.space}), &result))
	require.Nil(t, readVisibility(f.admin, result.CreateAgent.Node.ID))
}

func TestAgentIntentsRefuseInvalidInputOverHTTP(t *testing.T) {
	f, account := contributorWriteFixture(t, 1)
	ctx := t.Context()
	created := struct {
		CreateAgent struct{ Node struct{ ID uuid.UUID } }
	}{}
	create := func(variables map[string]any) []string {
		return f.call(t, f.admin, createContributorDocument, variables, &created)
	}
	require.Equal(t, []string{"VALIDATION"}, create(map[string]any{"account": account, "blueprint": []any{}}))
	_, err := f.pool.Exec(ctx, `UPDATE ai_engine SET enabled=false WHERE name='expert'`)
	require.NoError(t, err)
	require.Equal(t, []string{"UNAVAILABLE"}, create(contributorInput(account, "Disabled", map[string]any{"engine": "expert", "knowledge_source": "none"})))
	_, err = f.pool.Exec(ctx, `UPDATE ai_engine SET enabled=true WHERE name='expert'`)
	require.NoError(t, err)

	for _, invalid := range []map[string]any{
		{"engine": "expert", "knowledge_source": "unknown"},
		{"engine": "expert", "knowledge_source": "space"},
		{"engine": "expert", "knowledge_source": "none", "knowledge": f.space},
		{"engine": "expert", "knowledge_source": "none", "posts": []any{postControlsBlueprint("text", "Invalid seed", map[string]any{}, nil)}},
		{"engine": "openai-assistant", "knowledge_source": "none", "config": map[string]any{"external": map[string]any{"api_key": 42}}},
	} {
		require.Equal(t, []string{"VALIDATION"}, create(contributorInput(account, "Refused", invalid)))
	}
	var before int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='virtual_contributor'`, account).Scan(&before))
	require.Zero(t, before, "invalid config rolls back the contributor graph")

	valid := contributorInput(account, "Valid contributor", map[string]any{"engine": "expert", "knowledge_source": "owned"})
	require.Empty(t, create(valid))
	agent := created.CreateAgent.Node.ID
	require.NotEqual(t, uuid.Nil, agent)
	require.Equal(t, []string{"ENTITLEMENT"}, create(valid))
	const update = `mutation($id:UUID!,$config:JSON,$knowledge:UUID){updateAgent(id:$id,config:$config,knowledge:$knowledge){id}}`
	for _, config := range []any{[]int{1}, map[string]any{"unknown": true}} {
		require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, update, map[string]any{"id": agent, "config": config}, new(any)))
	}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, update, map[string]any{"id": agent, "knowledge": f.memo}, new(any)))

	var foreign uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'private-knowledge','Private knowledge',
	 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
	 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, f.outsider).Scan(&foreign))
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, update, map[string]any{"id": agent, "knowledge": foreign}, new(any)))

	_, err = f.pool.Exec(ctx, `UPDATE ai_persona SET config='[]' WHERE id=(SELECT ai_persona_id FROM agent WHERE id=$1)`, agent)
	require.NoError(t, err)
	require.Equal(t, []string{"UNAVAILABLE"}, f.call(t, f.admin, update,
		map[string]any{"id": agent, "config": map[string]any{"prompts": []string{"Fixture"}}}, new(any)))
}

func TestContributorModelMigrationAndWorkshopPersistence(t *testing.T) {
	f, account := contributorWriteFixture(t, 3)
	ctx := t.Context()
	var result struct {
		CreateAgent struct{ Node struct{ ID uuid.UUID } }
	}
	vars := contributorInput(account, "Responses contributor", map[string]any{
		"engine": "openai-assistant", "knowledge_source": "none", "config": map[string]any{
			"model": "gpt-5.4-mini", "prompts": []string{"Use the saved instructions"},
			"external": map[string]any{"assistant_id": "asst_retired", "api_key": "synthetic-preserved"},
		},
	})
	require.Empty(t, f.call(t, f.admin, createContributorDocument, vars, &result))
	agent := result.CreateAgent.Node.ID
	var persona, secret uuid.UUID
	var sealed []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.id,s.id,s.ciphertext FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id
  JOIN secret s ON s.id=(p.config#>>'{external,secret_id}')::uuid WHERE a.id=$1`, agent).Scan(&persona, &secret, &sealed))
	const update = `mutation($id:UUID!,$config:JSON!){updateAgent(id:$id,config:$config){id config}}`
	change := map[string]any{"id": agent, "config": map[string]any{"external": map[string]any{"assistant_id": nil}}}
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, update, change, new(any)))
	var previousID string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT config#>>'{external,assistant_id}' FROM ai_persona WHERE id=$1`, persona).Scan(&previousID))
	require.Equal(t, "asst_retired", previousID)
	require.Empty(t, f.call(t, f.admin, update, change, new(any)))
	var stored json.RawMessage
	var preserved []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.config,s.ciphertext FROM ai_persona p JOIN secret s ON s.owner_entity_id=p.id AND s.id=$2 WHERE p.id=$1`, persona, secret).Scan(&stored, &preserved))
	require.Equal(t, sealed, preserved)
	require.JSONEq(t, `{"model":"gpt-5.4-mini","prompts":["Use the saved instructions"],"external":{"assistant_id":null,"secret_id":"`+secret.String()+`"}}`, string(stored))

	graph, err := os.ReadFile("../../docs/prompt-graphs/workshop-design.json")
	require.NoError(t, err)
	vars = contributorInput(account, "Workshop contributor", map[string]any{"engine": "libra-flow", "knowledge_source": "owned", "config": map[string]any{"prompt_graph": json.RawMessage(`{"start":"old","end":"old","nodes":[{"name":"old","system":true,"prompt":"Guide"}],"edges":[{"from":"old","to":null}]}`)}})
	require.Empty(t, f.call(t, f.admin, createContributorDocument, vars, &result))
	workshop := result.CreateAgent.Node.ID
	var readBack struct {
		UpdateAgent struct{ Config json.RawMessage }
	}
	for _, patch := range []string{`{"start":"old"}`, `{"edges":[{"from":"old","to":"old"}]}`} {
		require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": workshop, "config": map[string]any{"prompt_graph": json.RawMessage(patch)}}, &readBack))
		var saved struct {
			PromptGraph struct {
				Nodes []any
				End   string
			} `json:"prompt_graph"`
		}
		require.NoError(t, json.Unmarshal(readBack.UpdateAgent.Config, &saved))
		require.Len(t, saved.PromptGraph.Nodes, 1)
		require.Equal(t, "old", saved.PromptGraph.End)
	}
	require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": workshop, "config": map[string]any{"prompt_graph": json.RawMessage(graph)}}, &readBack))
	require.JSONEq(t, `{"prompt_graph":`+string(graph)+`}`, string(readBack.UpdateAgent.Config))
	require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": workshop, "config": readBack.UpdateAgent.Config}, new(any)))
	var savedGraph json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.config->'prompt_graph' FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, result.CreateAgent.Node.ID).Scan(&savedGraph))
	require.JSONEq(t, string(graph), string(savedGraph))
	// A legacy partial patch cannot turn the saved workshop into a mixed-format graph.
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, update, map[string]any{"id": workshop, "config": map[string]any{"prompt_graph": map[string]any{"start": "old"}}}, new(any)))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.config->'prompt_graph' FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, workshop).Scan(&savedGraph))
	require.JSONEq(t, string(graph), string(savedGraph))
	legacy := `{"start":"old","end":"old","nodes":[{"name":"old","system":true,"prompt":"Guide"}],"edges":[{"from":"old","to":null}]}`
	require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": workshop, "config": map[string]any{"prompt_graph": json.RawMessage(legacy)}}, &readBack))
	require.JSONEq(t, `{"prompt_graph":`+legacy+`}`, string(readBack.UpdateAgent.Config))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.config->'prompt_graph' FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, workshop).Scan(&savedGraph))
	require.JSONEq(t, legacy, string(savedGraph))
	vars = contributorInput(account, "Keyless contributor", map[string]any{"engine": "generic", "knowledge_source": "none"})
	require.Empty(t, f.call(t, f.admin, createContributorDocument, vars, &result))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.config FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id WHERE a.id=$1`, result.CreateAgent.Node.ID).Scan(&stored))
	require.JSONEq(t, `{}`, string(stored))
}
