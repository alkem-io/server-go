package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestVCTransitionRollsBackWhenKnownInvocationDisappears(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	transition := sqlc.TransitionVCInvocationParams{
		ID: uuid.New(), Agent: system, Sender: system, Room: system, Account: system, RequestedAt: time.Now(),
		CurrentStatus: "pending", NextStatus: "failed",
	}
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,created_at)
	 VALUES($1,$2,$2,'query',$2,$2,$3)`, transition.ID, system, transition.RequestedAt)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM ai_invocation WHERE id=$1`, transition.ID)
	require.NoError(t, err)

	err = writeOnly(ctx, store, func(ctx context.Context, bound *BoundStore) error {
		_, err := transitionVCInvocation(ctx, bound, transition)
		return err
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	var exists bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_invocation WHERE id=$1)`, transition.ID).Scan(&exists))
	require.False(t, exists)
}

func TestVCInvocationConfigurationAndHistory(t *testing.T) {
	persona, user, secret := uuid.New(), uuid.New(), uuid.New()
	row := sqlc.StartVCInvocationInputRow{
		Engine: "openai-assistant", Persona: persona, OnBehalfOf: user, Body: "Follow up",
		Config:   []byte(`{"model":"gpt-5.4-mini","prompts":["Saved instructions"],"external":{"assistant_id":null,"secret_id":"` + secret.String() + `"}}`),
		SecretID: secret, Ciphertext: []byte("sealed"),
		History: []byte(`[{"role":"human","content":"Prior question"},{"role":"assistant","content":"Prior answer"}]`),
	}
	store := VCInvocationStore{OpenSecret: func(id uuid.UUID, sealed []byte) ([]byte, error) {
		require.Equal(t, secret, id)
		require.Equal(t, []byte("sealed"), sealed)
		return []byte("synthetic-provider-key"), nil
	}}
	input, err := store.vcInvocationInput(row)
	require.NoError(t, err)
	require.Equal(t, "Follow up", input.Message)
	require.Equal(t, user, input.UserID)
	require.Equal(t, persona, input.PersonaID)
	require.Equal(t, []string{"Saved instructions"}, input.Prompt)
	require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "Prior question"}, {Role: "assistant", Content: "Prior answer"}}, input.History)
	require.Equal(t, &app.VCExternal{Model: "gpt-5.4-mini", APIKey: "synthetic-provider-key"}, input.External)

	row.Engine, row.Config, row.History = "generic", []byte(`{}`), []byte(`[]`)
	keyless, err := store.vcInvocationInput(row)
	require.NoError(t, err)
	require.Nil(t, keyless.External)
	require.Empty(t, keyless.History)
	row.Config = []byte(`{"external":{"assistant_id":"asst_retired"}}`)
	retired, err := store.vcInvocationInput(row)
	require.NoError(t, err)
	require.Equal(t, "asst_retired", retired.External.AssistantID)
}

// vcCommentChain makes a post's comments room with a contributor that may reply there, and the root of one chain.
func vcCommentChain(t *testing.T, pool *pgxpool.Pool) (room, author, account, agent, root uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	room, author, _ = modelRoom(t, pool)
	owner, account := modelUser(t, pool)
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Chain contributor','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`, account, owner).Scan(&agent))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,parent_id,'member' FROM entity WHERE id=$2`, agent, room)
	require.NoError(t, err)
	// A contributor can reply on a post's comment thread. A comments room
	// directly below a space does not grant that privilege.
	var post uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',parent_id,NULL,'Discussion',NULL,NULL,$2),'text',now(),$2
 FROM entity WHERE id=$1 RETURNING id`, room, author).Scan(&post))
	_, err = pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, author).Scan(&room))
	root, err = writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", txn: "root", body: `{"body":"Selected root"}`})
	require.NoError(t, err)
	return room, author, account, agent, root
}

// vcChainHistoryPlan asks a follow-up on the chain and returns the executed plan of its history read.
func vcChainHistoryPlan(t *testing.T, pool *pgxpool.Pool, room, author, account, agent, root uuid.UUID, txn string) vcHistoryPlan {
	t.Helper()
	ctx := t.Context()
	question, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", txn: txn, root: &root, body: `{"body":"Follow up"}`})
	require.NoError(t, err)
	invocation := app.VCInvocationID(question, agent)
	_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id)
 VALUES($1,$2,$3,'query',$4,$5)`, invocation, agent, author, room, account)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE message`)
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	require.NoError(t, pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: author, Effective: author}))
	var raw json.RawMessage
	require.NoError(t, tx.QueryRow(ctx, `EXPLAIN (ANALYZE,FORMAT JSON) `+sqlc.StartVCInvocationInput, vcFailureNotice, invocation, question).Scan(&raw))
	var plan []struct{ Plan vcHistoryPlan }
	require.NoError(t, json.Unmarshal(raw, &plan))
	require.Equal(t, float64(1), plan[0].Plan.Rows, "the admitted invocation must return one input: %s", raw)
	return plan[0].Plan
}

func TestVCInvocationSparseChainCandidateWork(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	room, author, account, agent, root := vcCommentChain(t, pool)
	// The selected chain stays sparse while unrelated chains fill the same room.
	_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,g+1,t.id,$2,'{"body":"Unrelated chain"}' FROM generate_series(1,20000) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='text'`, room, author)
	require.NoError(t, err)
	examined, indexed := vcChainHistoryPlan(t, pool, room, author, account, agent, root, "question").messageWork()
	require.True(t, indexed, "the executed sparse-chain branch uses idx_message_root")
	require.Less(t, examined, float64(50), "unrelated room chains must not be filtered as candidates")
	t.Logf("message candidate rows examined with 20,000 unrelated chains: %.0f", examined)
}

// A long chain is read through a window of its newest replies, so the replies read stop growing with its length.
func TestVCInvocationLongChainCandidateWork(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	room, author, account, agent, root := vcCommentChain(t, pool)
	// The room's other comments, each with a reply of its own and all newer than the chain, so the planner sees
	// relations as a comments room holds them and not a table in which every reply answers one message.
	_, err := pool.Exec(ctx, `WITH comment AS (
 INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1000000+g*2,t.id,$2,'{"body":"Another comment"}' FROM generate_series(1,5000) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='text'
 RETURNING id,origin_server_ts,kind_id
)
INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,reply_root_id,payload)
SELECT $1,origin_server_ts+1,kind_id,$2,id,'reply',id,'{"body":"Its reply"}' FROM comment`, room, author)
	require.NoError(t, err)
	// Replies as the comments view writes them: each answers the root and names it as its chain. Their blank
	// bodies can never be turns, so nothing is admitted and the read goes as far as it is allowed to.
	grow := func(from, to int) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,reply_root_id,payload)
 SELECT $1,1+g,t.id,$2,$3,'reply',$3,'{"body":" "}' FROM generate_series($4::int,$5::int) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='text'`, room, author, root, from, to)
		require.NoError(t, err)
	}
	// The row counts below hold for the plan this test requires: the window is read by walking idx_message_root.
	window := func(plan vcHistoryPlan) (float64, float64) {
		t.Helper()
		all, indexed := plan.messageWork()
		require.True(t, indexed, "the chain window walks idx_message_root")
		return plan.indexWork("idx_message_root"), all
	}
	grow(1, 5000)
	shorter, shorterAll := window(vcChainHistoryPlan(t, pool, room, author, account, agent, root, "after 5,000"))
	grow(5001, 20000)
	longer, longerAll := window(vcChainHistoryPlan(t, pool, room, author, account, agent, root, "after 20,000"))
	require.Less(t, shorter, float64(2100), "the chain window bounds the replies read")
	require.Equal(t, shorter, longer, "four times the replies, the same window")
	// The lookup of the root's own edit is outside the window. The relation index does not hold the relation kind,
	// so it passes over every reply that answers the root, and the total grows with the chain. The totals are
	// approximate: the plan reports that lookup as an average over the candidates.
	t.Logf("chain window rows examined with 5,000 replies: %.0f, with 20,000: %.0f; all message rows examined: about %.0f and %.0f",
		shorter, longer, shorterAll, longerAll)
}

type vcHistoryPlan struct {
	Relation string          `json:"Relation Name"`
	Index    string          `json:"Index Name"`
	Rows     float64         `json:"Actual Rows"`
	Removed  float64         `json:"Rows Removed by Filter"`
	Loops    float64         `json:"Actual Loops"`
	Plans    []vcHistoryPlan `json:"Plans"`
}

func (p vcHistoryPlan) messageWork() (float64, bool) {
	return p.messageWorkUsing("idx_message_root")
}

// indexWork returns the rows examined through one index.
func (p vcHistoryPlan) indexWork(index string) float64 {
	work := float64(0)
	if p.Index == index {
		work = (p.Rows + p.Removed) * p.Loops
	}
	for _, child := range p.Plans {
		work += child.indexWork(index)
	}
	return work
}

func (p vcHistoryPlan) messageWorkUsing(index string) (float64, bool) {
	work := float64(0)
	indexed := p.Index == index && p.Loops > 0
	if p.Relation == "message" {
		work = (p.Rows + p.Removed) * p.Loops
	}
	for _, child := range p.Plans {
		rows, childIndexed := child.messageWorkUsing(index)
		work += rows
		indexed = indexed || childIndexed
	}
	return work, indexed
}

func TestVCInvocationConversationCandidateWork(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	owner := createTestUser(t, ctx, pool, "vc-conversation-plan", "vc-conversation-plan@example.test")
	peer := createTestUser(t, ctx, pool, "vc-conversation-plan-peer", "vc-conversation-plan-peer@example.test")
	var room, agent uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by)
 SELECT 'room', id, $1 FROM entity WHERE entity_type='messaging' AND parent_id=platform_id() RETURNING id`, owner.UserID).Scan(&room); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'group')`, room)
		return err
	}))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Conversation contributor','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`,
		owner.AccountID, owner.UserID).Scan(&agent))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$4,'member'),($2,$4,'member'),($3,$4,'member')`,
		owner.UserID, peer.UserID, agent, room)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,g+1,t.id,$2,'{"body":"Unrelated turn"}' FROM generate_series(1,20000) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='text'`, room, owner.UserID)
	require.NoError(t, err)
	// Asks a question after everything stored so far and measures the rows its history read examines.
	examine := func(txn string) float64 {
		t.Helper()
		question, err := writeModelMessage(pool, modelMessageWrite{actor: owner.UserID, scope: room, kind: "text", txn: txn, body: `{"body":"Follow up"}`})
		require.NoError(t, err)
		invocation := app.VCInvocationID(question, agent)
		_, err = pool.Exec(ctx, `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id)
 VALUES($1,$2,$3,'query',$4,$5)`, invocation, agent, owner.UserID, room, owner.AccountID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `ANALYZE message`)
		require.NoError(t, err)
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		require.NoError(t, pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: owner.UserID, Effective: owner.UserID}))
		var raw json.RawMessage
		require.NoError(t, tx.QueryRow(ctx, `EXPLAIN (ANALYZE,FORMAT JSON) `+sqlc.StartVCInvocationInput, vcFailureNotice, invocation, question).Scan(&raw))
		var plan []struct{ Plan vcHistoryPlan }
		require.NoError(t, json.Unmarshal(raw, &plan))
		require.Equal(t, float64(1), plan[0].Plan.Rows, "the admitted invocation must return one input")
		examined, indexed := plan[0].Plan.messageWorkUsing("message_scope_id_origin_server_ts_key")
		// This test requires a plan: the window is read by walking the scope/timestamp index. Given that walk, no
		// more of the room than the window is read, whatever the plan does with the rows above it.
		require.True(t, indexed, "the conversation candidate window walks the scope/timestamp index: %s", raw)
		require.Less(t, examined, float64(2100), "the fixed candidate window bounds room history work: %s", raw)
		return examined
	}
	// The walk can stop once twenty turns are admitted. Whether it does is the executor's choice, so it is logged.
	turns := examine("question")
	t.Logf("conversation message rows examined with 20,000 room messages: %.0f", turns)
	// With only read markers before the question no turn is admitted and the walk ends with the window, not the room.
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,state_key,relation_id,relation_kind,payload)
 SELECT m.scope_id,m.origin_server_ts+g,t.id,$2,'reader-'||g,m.id,'receipt','{}'
 FROM (SELECT id,scope_id,origin_server_ts FROM message WHERE scope_id=$1 ORDER BY origin_server_ts DESC LIMIT 1) m
 CROSS JOIN generate_series(1,20000) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='receipt'`, room, peer.UserID)
	require.NoError(t, err)
	markers := examine("question after read markers")
	require.GreaterOrEqual(t, markers, float64(2000), "the whole window is read when it admits no turn")
	t.Logf("conversation message rows examined with 20,000 newer read markers: %.0f", markers)
}

func TestVCInvocationEffectiveKnowledge(t *testing.T) {
	selected := uuid.New()
	for _, engine := range []string{"guidance", "expert", "generic", "libra-flow", "openai-assistant"} {
		t.Run(engine, func(t *testing.T) {
			row := sqlc.StartVCInvocationInputRow{Engine: engine, KnowledgeEntityID: &selected,
				Config: []byte(`{}`), History: []byte(`[]`)}
			input, err := (VCInvocationStore{}).vcInvocationInput(row)
			require.NoError(t, err)
			if engine == "guidance" {
				require.Nil(t, input.KnowledgeID)
				raw, err := json.Marshal(input)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "bodyOfKnowledgeID")
				require.NotContains(t, string(raw), selected.String())
			} else {
				require.Equal(t, &selected, input.KnowledgeID)
			}
			require.Equal(t, &selected, row.KnowledgeEntityID)
		})
	}
}
