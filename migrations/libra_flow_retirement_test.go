package migrations_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

const retirement = "0019_vc_retire_libra_flow.up.sql"

// beforeRetirement brings an empty database to the version before Libra Flow was retired.
func beforeRetirement(ctx context.Context, t *testing.T) *pgxpool.Pool {
	t.Helper()
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	require.Contains(t, names, retirement)
	earlier := fstest.MapFS{}
	for _, name := range names {
		if name < retirement {
			body, err := migrations.FS.ReadFile(name)
			require.NoError(t, err)
			earlier[name] = &fstest.MapFile{Data: body}
		}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, earlier))
	return pool
}

// workshopDigest is the SHA-256 of the graph the retirement gives a contributor that has none, as canonical JSON:
// parsed, keys sorted, no insignificant whitespace. The graph equalled docs/prompt-graphs/workshop-design.json at
// commit 823c155. The migration is frozen from then on, while the documented graph may move on.
const workshopDigest = "763011d3c8aef868ddf95f47186e3586bd940bbb39c2ddba644551ae22541756"

// workshopGraph reads the graph from the migration and holds it to the pinned digest.
func workshopGraph(t *testing.T) string {
	t.Helper()
	body, err := migrations.FS.ReadFile(retirement)
	require.NoError(t, err)
	parts := strings.Split(string(body), "$workshop$")
	require.Len(t, parts, 3)
	var graph any
	require.NoError(t, json.Unmarshal([]byte(parts[1]), &graph))
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	require.NoError(t, encoder.Encode(graph))
	digest := sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n")))
	require.Equal(t, workshopDigest, hex.EncodeToString(digest[:]), "the retirement must carry the workshop graph it was written with")
	return parts[1]
}

type retiredPersona struct {
	Engine    string
	Config    string
	Knowledge *uuid.UUID
	Kind      string
	Key       []byte
}

// Retiring Libra Flow moves its contributors to the generic engine. One without a saved graph gets the workshop
// graph, a saved graph stays, and nothing else of a contributor changes. Generic contributors are not touched.
func TestRetiringLibraFlowMovesItsContributorsToGeneric(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool := beforeRetirement(ctx, t)
	var owner, space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('workshop-owner','workshop@test.invalid','Work','Shop','Workshop Owner')->>'user_id')::uuid`).Scan(&owner))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'workshop-source','Workshop source','{
 "allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	const own = `{"start":"own","end":"own","nodes":[{"name":"own","system":true,"prompt":"Guide"}],"edges":[{"from":"own","to":null}]}`
	create := func(engine, config, source string, selected *uuid.UUID) uuid.UUID {
		t.Helper()
		var agent, persona uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_agent_graph(
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Contributor',$2,$3::jsonb,$4,$5,p_created_by=>$1)->>'agent_id')::uuid`,
			owner, engine, config, source, selected).Scan(&agent))
		require.NoError(t, pool.QueryRow(ctx, `SELECT ai_persona_id FROM agent WHERE id=$1`, agent).Scan(&persona))
		_, err := pool.Exec(ctx, `INSERT INTO secret(owner_entity_id,kind,ciphertext) VALUES($1,'api_key',$2)`, persona, []byte("sealed "+agent.String()))
		require.NoError(t, err)
		return agent
	}
	read := func(agent uuid.UUID) (p retiredPersona) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT p.engine,p.config::text,a.knowledge_entity_id,a.knowledge_kind,s.ciphertext
 FROM agent a JOIN ai_persona p ON p.id=a.ai_persona_id JOIN secret s ON s.owner_entity_id=p.id WHERE a.id=$1`, agent).
			Scan(&p.Engine, &p.Config, &p.Knowledge, &p.Kind, &p.Key))
		return p
	}
	settings := `"model":"gpt-5.4-mini","prompts":["Keep the saved instructions"]`
	bare := create("libra-flow", `{`+settings+`}`, "space", &space)
	empty := create("libra-flow", `{}`, "owned", nil)
	cleared := create("libra-flow", `{"prompt_graph":null}`, "none", nil)
	saved := create("libra-flow", `{`+settings+`,"prompt_graph":`+own+`}`, "owned", nil)
	generic := create("generic", `{`+settings+`}`, "owned", nil)
	genericSaved := create("generic", `{"prompt_graph":`+own+`}`, "space", &space)
	expert := create("expert", `{}`, "owned", nil)
	before := map[uuid.UUID]retiredPersona{}
	for _, agent := range []uuid.UUID{bare, empty, cleared, saved, generic, genericSaved, expert} {
		before[agent] = read(agent)
	}

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))

	graph := workshopGraph(t)
	for agent, config := range map[uuid.UUID]string{
		bare:    `{` + settings + `,"prompt_graph":` + graph + `}`,
		empty:   `{"prompt_graph":` + graph + `}`,
		cleared: `{"prompt_graph":` + graph + `}`,
		saved:   before[saved].Config,
	} {
		moved := read(agent)
		require.Equal(t, "generic", moved.Engine)
		require.JSONEq(t, config, moved.Config)
		moved.Engine, moved.Config = before[agent].Engine, before[agent].Config
		require.Equal(t, before[agent], moved, "the knowledge source and the sealed key stay as they were")
	}
	for _, agent := range []uuid.UUID{generic, genericSaved, expert} {
		require.Equal(t, before[agent], read(agent), "a contributor of another engine is not touched")
	}
	var subject *string
	var enabled bool
	var capabilities string
	require.NoError(t, pool.QueryRow(ctx, `SELECT subject,enabled,capabilities::text FROM ai_engine WHERE name='libra-flow'`).Scan(&subject, &enabled, &capabilities))
	require.Nil(t, subject)
	require.False(t, enabled)
	require.NotContains(t, capabilities, "history")
	require.NotContains(t, capabilities, "ingest")
}

// A database without a Libra Flow contributor only loses the engine's route.
func TestRetiringLibraFlowWithoutContributors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool := beforeRetirement(ctx, t)
	var personas int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ai_persona`).Scan(&personas))
	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	var after, routed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ai_persona`).Scan(&after))
	require.Equal(t, personas, after)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ai_engine WHERE name='libra-flow' AND (enabled OR subject IS NOT NULL)`).Scan(&routed))
	require.Zero(t, routed)
}
