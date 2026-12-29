package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

const readRulesNodeQuery = `query ReadRulesNode($id: UUID!) { node(id: $id) { id entityType } }`

type readRulesFixture struct {
	owner   *pgxpool.Pool
	runtime *pgxpool.Pool
	trace   *nodeAboutTrace
	handler http.Handler
	actors  map[string]app.ActorContext
	targets map[string]uuid.UUID
}

// One tree as the product writes it: a public top-level space, a public level-1 subspace and a private
// level-2 subspace, a published post at each level, a response and a draft.
func newReadRulesFixture(t *testing.T) *readRulesFixture {
	t.Helper()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	user := func(name string) (id, account uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Rules',$2,$2) g) user_graph`, uuid.NewString()+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	admin, account := user("Admin")
	member, _ := user("Member")
	outsider, _ := user("Outsider")
	platform, _ := user("Platform")
	support, _ := user("Support")
	space := func(parent *uuid.UUID, name, policy string, supportOptIn bool) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(COALESCE($1,platform_id()),$2,$3,
 jsonb_strip_nulls(jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,
 'subspace_invites',false,'parent_rights_policy',$4::text,'allow_platform_support_as_admin',$7::boolean,
 'visibility',CASE WHEN $1::uuid IS NULL THEN 'active' END)),
 CASE WHEN $1::uuid IS NULL THEN $5::uuid END,$6)`,
			parent, "rules-"+uuid.NewString(), name, policy, account, admin, supportOptIn).Scan(&id))
		return id
	}
	root := space(nil, "Rules root", "inherit", false)
	child := space(&root, "Rules public child", "inherit", false)
	private := space(&child, "Rules private grandchild", "closed", false)
	// a fully private tree whose top space opted in to platform support
	optRoot := space(nil, "Rules opted-in root", "closed", true)
	optChild := space(&optRoot, "Rules opted-in child", "closed", false)
	optGrandchild := space(&optChild, "Rules opted-in grandchild", "closed", false)
	// only the top space decides here: its public child would pass the parent predicates on its own
	privateTop := space(nil, "Rules private top", "closed", false)
	publicUnderPrivate := space(&privateTop, "Rules public under private top", "inherit", false)
	faceUnderPrivateTop := space(&publicUnderPrivate, "Rules private under public under private top", "closed", false)
	archivedTop := space(nil, "Rules archived top", "inherit", false)
	publicUnderArchived := space(&archivedTop, "Rules public under archived top", "inherit", false)
	faceUnderArchivedTop := space(&publicUnderArchived, "Rules private under public under archived top", "closed", false)
	_, err = tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`, archivedTop)
	require.NoError(t, err)
	post := func(parent uuid.UUID, status string, creator uuid.UUID) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types)
 VALUES(create_entity_with_profile('post',$1,NULL,'Rules post',NULL,NULL,$2),'text',ARRAY['post']) RETURNING id`, parent, creator).Scan(&id))
		// The post status is its draft_filter fact.
		_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, id, status)
		require.NoError(t, err)
		return id
	}
	f := &readRulesFixture{owner: owner,
		actors: map[string]app.ActorContext{
			"visitor":    {Anonymous: true},
			"admin":      {Requester: admin, Effective: admin},
			"member":     {Requester: member, Effective: member},
			"non-member": {Requester: outsider, Effective: outsider},
			"platform":   {Requester: platform, Effective: platform},
			"support":    {Requester: support, Effective: support},
		},
		targets: map[string]uuid.UUID{
			"L0 space": root, "L1 space": child, "L2 private space": private,
			"opted-in L1 private space": optChild, "opted-in L2 private space": optGrandchild,
			"L2 private under public L1 under private top": faceUnderPrivateTop, "L2 private under public L1 under archived top": faceUnderArchivedTop,
			"archived L0 space": archivedTop, "L1 space under archived top": publicUnderArchived,
			"L0 post": post(root, "published", admin), "L1 post": post(child, "published", admin),
			"L2 post": post(private, "published", admin),
		},
	}
	f.targets["response"] = post(f.targets["L1 post"], "published", member)
	f.targets["draft"] = post(child, "draft", member)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,s,'member' FROM unnest($2::uuid[]) s`, member, []uuid.UUID{root, child, private})
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access'),($2,platform_id(),'support')`, platform, support)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	// One database role, like legacy: the server runs on the owner's connection.
	configuration := owner.Config().Copy()
	f.trace = &nodeAboutTrace{}
	configuration.ConnConfig.Tracer = f.trace
	f.runtime, err = pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(f.runtime.Close)
	store := registeredStore(t, pgscope.New(f.runtime))
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	services := &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store, Domain: "platform.test"},
		Viewer: &app.ViewerService{Reader: store, Accounts: store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()}), true, false)
	return f
}

// served reports whether the node came back over HTTP for the actor; a refusal is a null node, never an error.
func (f *readRulesFixture) served(t *testing.T, actor app.ActorContext, id uuid.UUID) bool {
	t.Helper()
	server := httptest.NewServer(middleware.RequestID(zaptest.NewLogger(t), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
	})))
	defer server.Close()
	body, err := json.Marshal(map[string]any{"query": readRulesNodeQuery, "variables": map[string]any{"id": id}})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result struct {
		Data *struct {
			Node *struct {
				ID uuid.UUID `json:"id"`
			} `json:"node"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Empty(t, result.Errors, "an answered question is data or a null node, not an error")
	require.NotNil(t, result.Data)
	if result.Data.Node == nil {
		return false
	}
	require.Equal(t, id, result.Data.Node.ID)
	return true
}

// answered asks the evaluator through the product's bound read scope as the runtime role.
func (f *readRulesFixture) answered(t *testing.T, actor app.ActorContext, id uuid.UUID, privilege app.AuthorizationPrivilege) bool {
	t.Helper()
	var decisions []app.AuthorizationDecision
	require.NoError(t, pgscope.New(f.runtime).Read(app.WithActor(t.Context(), actor), time.Minute, pgx.TxOptions{},
		func(ctx context.Context, view *pgscope.View) (err error) {
			decisions, err = view.EvaluateAuthorization(ctx, []app.AuthorizationDemand{{Target: id, Privilege: privilege}}, false)
			return err
		}))
	require.Len(t, decisions, 1)
	return decisions[0].Allowed
}

var readRulesActors = []string{"visitor", "admin", "member", "non-member", "platform"}

func TestReadRulesEveryLevelOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	for target, allowed := range map[string][]bool{
		"L0 space":         {true, true, true, true, true},
		"L1 space":         {true, true, true, true, true},
		"L2 private space": {true, true, true, true, true},
	} {
		for i, actor := range readRulesActors {
			t.Run(target+"/"+actor, func(t *testing.T) {
				require.Equal(t, allowed[i], f.served(t, f.actors[actor], f.targets[target]))
			})
		}
	}
}

// The reader declares no Post node fields yet, so posts are asked at the evaluator entry the product uses.
func TestReadRulesPostsAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	for _, test := range []struct {
		target    string
		privilege app.AuthorizationPrivilege
		allowed   []bool
	}{
		{"L0 post", "READ", []bool{true, true, true, true, true}},
		{"L1 post", "READ", []bool{true, true, true, true, true}},
		{"L2 post", "READ", []bool{false, true, true, false, true}},
		{"response", "READ", []bool{true, true, true, true, true}},
		{"draft", "READ", []bool{false, true, true, false, false}},
	} {
		for i, actor := range readRulesActors {
			t.Run(test.target+"/"+string(test.privilege)+"/"+actor, func(t *testing.T) {
				require.Equal(t, test.allowed[i], f.answered(t, f.actors[actor], f.targets[test.target], test.privilege))
			})
		}
	}
}

func TestReadRulesUsesDeclaredDefaultForMissingPostFact(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	post := f.targets["L0 post"]
	require.True(t, f.answered(t, f.actors["visitor"], post, "READ"))

	var visitor uuid.UUID
	require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT id FROM public.entity WHERE entity_type='anonymous'`).Scan(&visitor))
	connection := f.runtime.Config().ConnConfig.Copy()
	connection.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	for i := range 20 {
		t.Run(fmt.Sprint(i+1), func(t *testing.T) {
			first, second := readMissingPostFactOnFreshBackend(t, connection, visitor, post)
			require.Equal(t, "true", first, "first READ on a fresh backend takes the declared default")
			require.Equal(t, "true", second, "the repeated READ takes the same default")
		})
	}
}

// Match the fresh-backend witness: no authorization call precedes the first READ,
// and the only fixture write is rolled back on its own connection.
func readMissingPostFactOnFreshBackend(t *testing.T, config *pgx.ConnConfig, visitor, post uuid.UUID) (string, string) {
	t.Helper()
	ctx := t.Context()
	conn, err := pgx.ConnectConfig(ctx, config)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close(context.WithoutCancel(ctx))) }()
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, statement := range []string{
		fmt.Sprintf("SET LOCAL app.requester='%s'", visitor),
		fmt.Sprintf("SET LOCAL app.actor='%s'", visitor),
		"SET LOCAL session_replication_role=replica",
	} {
		_, err = tx.Exec(ctx, statement)
		require.NoError(t, err)
	}
	deleted, err := tx.Exec(ctx, `DELETE FROM public.entity_fact WHERE entity_id=$1 AND fact_id='draft_filter'`, post)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted.RowsAffected())
	const read = `SELECT $1, (SELECT allowed::text FROM public.authz_evaluate(
 ARRAY[ROW($2,'READ')::public.authz_demand], false))`
	var label, first, second string
	require.NoError(t, tx.QueryRow(ctx, read, "call1", post).Scan(&label, &first))
	require.NoError(t, tx.QueryRow(ctx, read, "call2", post).Scan(&label, &second))
	require.NoError(t, tx.Rollback(ctx))
	return first, second
}

// The inputs the stamp keeps as a stored per-space flag are read live: a private level-2 space under a public parent
// and top space shows its face to everyone but stays unreadable; platform support reads below a top space that opted in.
func TestReadRulesTopSpaceInputsAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	for _, test := range []struct {
		target    string
		actor     string
		privilege app.AuthorizationPrivilege
		allowed   bool
	}{
		{"L2 private space", "visitor", "READ_META", true},
		{"L2 private space", "non-member", "READ_META", true},
		{"L2 private space", "visitor", "READ", false},
		{"L2 private space", "non-member", "READ", false},
		{"opted-in L2 private space", "visitor", "READ_META", false},
		{"L2 private under public L1 under private top", "visitor", "READ_META", false},
		{"L2 private under public L1 under private top", "non-member", "READ_META", false},
		{"L2 private under public L1 under archived top", "visitor", "READ_META", false},
		{"L2 private under public L1 under archived top", "non-member", "READ_META", false},
		{"opted-in L2 private space", "non-member", "READ_META", false},
		{"opted-in L1 private space", "support", "READ", true},
		{"opted-in L2 private space", "support", "READ", true},
		{"L2 private space", "support", "READ", false},
		// An archived top-level space keeps its hosting account admins' profile and licence reads, as legacy did.
		{"archived L0 space", "admin", "READ_META", true},
		{"archived L0 space", "admin", "READ_LICENSE", true},
		{"archived L0 space", "admin", "READ", false},
		{"archived L0 space", "non-member", "READ_META", false},
		{"L1 space under archived top", "admin", "READ_META", false},
	} {
		t.Run(test.target+"/"+string(test.privilege)+"/"+test.actor, func(t *testing.T) {
			require.Equal(t, test.allowed, f.answered(t, f.actors[test.actor], f.targets[test.target], test.privilege))
		})
	}
	require.True(t, f.served(t, f.actors["admin"], f.targets["archived L0 space"]))
	require.False(t, f.served(t, f.actors["non-member"], f.targets["archived L0 space"]))
}

// The real subtree request as each actor kind over HTTP: one ReadSubtreePage.
// Spaces nest two levels as seeded, so its fourth level is posts, served at their face
// (post read_meta_fields '{}'), each by the actor's own READ; limited to spaces it is the pre-order space page.
func TestReadRulesSubtreeFourLevelsOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	const query = `query($root:UUID!,$types:[String!]){subtree(root:$root,maxDepth:3,includeRoot:true,types:$types,first:20){edges{node{id entityType}}}}`
	for _, actor := range []string{"visitor", "member", "admin", "platform"} {
		for _, types := range [][]string{nil, {"space"}} {
			t.Run(fmt.Sprint(actor, types), func(t *testing.T) {
				var result struct {
					Data *struct {
						Subtree *struct {
							Edges []struct {
								Node struct {
									ID         uuid.UUID
									EntityType string
								}
							} `json:"edges"`
						} `json:"subtree"`
					} `json:"data"`
					Errors []struct {
						Extensions struct{ Code string } `json:"extensions"`
					} `json:"errors"`
					Extensions struct {
						SQL int `json:"sqlQueries"`
					} `json:"extensions"`
				}
				pages := f.trace.reads.Load()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
				}))
				defer server.Close()
				body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": f.targets["L0 space"], "types": types}})
				require.NoError(t, err)
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.Equal(t, pages+1, f.trace.reads.Load(), "one statement per page")
				require.Positive(t, result.Extensions.SQL)
				require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, query).MaxSQL)
				if types == nil {
					// a visitor reads the published posts of the readable spaces; a member and an admin also the private
					// space's post and the member's draft; content-full-access the private space's post, not another's draft
					require.Empty(t, result.Errors)
					want := []string{"L0 space", "L1 space", "L2 private space", "L0 post", "L1 post", "response"}
					switch actor {
					case "member", "admin":
						want = append(want, "L2 post", "draft")
					case "platform":
						want = append(want, "L2 post")
					}
					expected := make([]uuid.UUID, 0, len(want))
					listed := make([]uuid.UUID, 0, len(result.Data.Subtree.Edges))
					for _, name := range want {
						expected = append(expected, f.targets[name])
					}
					for _, edge := range result.Data.Subtree.Edges {
						listed = append(listed, edge.Node.ID)
					}
					require.ElementsMatch(t, expected, listed)
					return
				}
				require.Empty(t, result.Errors)
				var listed []uuid.UUID
				for _, edge := range result.Data.Subtree.Edges {
					require.Equal(t, "space", edge.Node.EntityType)
					listed = append(listed, edge.Node.ID)
				}
				require.Equal(t, []uuid.UUID{f.targets["L0 space"], f.targets["L1 space"], f.targets["L2 private space"]}, listed)
			})
		}
	}
}

func TestWalkAndScopedKindsOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	root := f.targets["L0 space"]
	room := func(parent uuid.UUID, kind string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.owner.QueryRow(t.Context(), `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,$2,p_created_by=>$3),$2::authz_entity_kind) RETURNING id`,
			parent, kind, f.actors["admin"].Requester).Scan(&id))
		return id
	}
	updates := room(root, "updates")
	comments := room(f.targets["L0 post"], "comments")
	const scoped = `query($root:UUID!,$kindTypes:[String!]){subtree(root:$root,maxDepth:2,
 types:["space","post","room"],kinds:["updates"],kindTypes:$kindTypes,first:20){edges{node{id}}}}`
	const walk = `query($root:UUID!,$types:[String!]!,$first:Int,$after:String){subtree:walk(root:$root,types:$types,
 maxDepth:3,first:$first,after:$after){edges{node{id}} pageInfo{hasNextPage endCursor}}}`
	for _, actor := range []string{"visitor", "non-member", "member", "admin"} {
		t.Run(actor, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
			}))
			t.Cleanup(server.Close)
			read := func(t *testing.T, query string, variables map[string]any) (result subtreeResponse) {
				t.Helper()
				variables["root"] = root
				body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
				require.NoError(t, err)
				pages := f.trace.reads.Load()
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.Equal(t, http.StatusOK, response.StatusCode)
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.Equal(t, pages+1, f.trace.reads.Load(), "one page statement per request")
				require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, query).MaxSQL)
				return result
			}

			allowed := actor == "member" || actor == "admin"
			t.Run("walk", func(t *testing.T) {
				// A post-only walk never visits the subspace branch, even when its posts are visible.
				require.Equal(t, []uuid.UUID{f.targets["L0 post"]}, read(t, walk, map[string]any{"types": []string{"post"}}).ids(t))
				// Both spaces are welcome and visible as faces. Continue from the first page.
				page := read(t, walk, map[string]any{"types": []string{"space"}, "first": 1})
				require.Equal(t, []uuid.UUID{f.targets["L1 space"]}, page.ids(t))
				require.True(t, page.Data.Subtree.PageInfo.HasNext)
				page = read(t, walk, map[string]any{"types": []string{"space"}, "first": 1, "after": page.Data.Subtree.PageInfo.After})
				require.Equal(t, []uuid.UUID{f.targets["L2 private space"]}, page.ids(t))
				require.False(t, page.Data.Subtree.PageInfo.HasNext)
				walked := read(t, walk, map[string]any{"types": []string{"space", "post"}}).ids(t)
				require.Equal(t, allowed, slices.Contains(walked, f.targets["L2 post"]), "welcome traversal keeps the evaluator's verdict")
			})
			var unscoped []uuid.UUID
			if f.answered(t, f.actors[actor], updates, "READ") {
				unscoped = append(unscoped, updates)
			}
			require.ElementsMatch(t, unscoped, read(t, scoped, map[string]any{}).ids(t), "omitted kindTypes narrows every type")
			want := []uuid.UUID{f.targets["L1 space"], f.targets["L2 private space"], f.targets["L0 post"], f.targets["L1 post"]}
			want = append(want, unscoped...)
			if allowed {
				want = append(want, f.targets["draft"])
			}
			listed := read(t, scoped, map[string]any{"kindTypes": []string{"room"}}).ids(t)
			require.ElementsMatch(t, want, listed, "only rooms are narrowed to the updates kind")
			require.NotContains(t, listed, comments)
		})
	}
}

func TestRoomSummariesOverHTTPAsRuntime(t *testing.T) {
	// Serial: it asserts on elapsed wall time.
	f := newReadRulesFixture(t)
	actor := f.actors["member"]
	root := f.targets["L0 space"]
	at := time.Date(2026, 11, 26, 13, 5, 0, 0, time.UTC)
	room := func(parent uuid.UUID, kind string, count int, last *time.Time) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.owner.QueryRow(t.Context(), `INSERT INTO room(id,kind,message_count,last_message_at)
 VALUES(create_entity_with_profile('room',$1,NULL,$2,p_created_by=>$3),$2::authz_entity_kind,$4,$5)
 RETURNING id`, parent, kind, f.actors["admin"].Requester, count, last).Scan(&id))
		require.True(t, f.answered(t, actor, id, "READ"))
		return id
	}
	updates := room(root, "updates", 7, &at)
	comments := room(f.targets["L0 post"], "comments", 0, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
	}))
	t.Cleanup(server.Close)
	type node struct {
		ID            uuid.UUID
		Typename      string `json:"__typename"`
		Kind          string
		MessageCount  *int
		LastMessageAt *time.Time
		Can           *struct{ CreateMessage bool }
	}
	type page struct {
		Data struct {
			Page struct{ Edges []struct{ Node node } }
		}
		Errors     []struct{ Extensions struct{ Code string } }
		Extensions struct {
			Queries  int     `json:"sqlQueries"`
			Controls int     `json:"sqlControls"`
			DBTime   float64 `json:"dbTimeMs"`
		}
	}
	read := func(t *testing.T, rootField, selection string) (result page, wall time.Duration, size int) {
		t.Helper()
		query := fmt.Sprintf(`query RoomCards($root:UUID!){page:%s(root:$root,types:["space","post","room"],maxDepth:2,first:20)
 {edges{node{id __typename %s}}}}`, rootField, selection)
		body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": root}})
		require.NoError(t, err)
		pages := f.trace.reads.Load()
		start := time.Now()
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		wall = time.Since(start)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Equal(t, pages+1, f.trace.reads.Load())
		require.LessOrEqual(t, result.Extensions.Queries, testkit.Budget(t, query).MaxSQL)
		return result, wall, len(raw)
	}
	const summary = `... on Room { kind messageCount lastMessageAt can { createMessage } }`
	for _, rootField := range []string{"subtree", "walk"} {
		t.Run(rootField, func(t *testing.T) {
			_, _, _ = read(t, rootField, "")
			identity, without, smaller := read(t, rootField, `... on Room @skip(if:true) { messageCount }`)
			full, with, larger := read(t, rootField, summary)
			require.Empty(t, identity.Errors)
			require.Empty(t, full.Errors)
			require.Equal(t, 2, identity.Extensions.Queries)
			require.Equal(t, identity.Extensions.Queries, full.Extensions.Queries)
			require.Equal(t, 2, identity.Extensions.Controls)
			require.Equal(t, identity.Extensions.Controls, full.Extensions.Controls)
			require.LessOrEqual(t, without, 500*time.Millisecond)
			require.LessOrEqual(t, with, 500*time.Millisecond)
			rooms := make(map[uuid.UUID]node)
			for _, edge := range full.Data.Page.Edges {
				if edge.Node.Typename == "Room" {
					rooms[edge.Node.ID] = edge.Node
				}
			}
			require.Len(t, rooms, 2)
			require.Equal(t, "UPDATES", rooms[updates].Kind)
			require.Equal(t, 7, *rooms[updates].MessageCount)
			require.True(t, at.Equal(*rooms[updates].LastMessageAt))
			require.Equal(t, "COMMENTS", rooms[comments].Kind)
			require.Equal(t, 0, *rooms[comments].MessageCount)
			require.Nil(t, rooms[comments].LastMessageAt)
			require.Equal(t, f.answered(t, actor, updates, "CREATE_MESSAGE"), rooms[updates].Can.CreateMessage)
			t.Logf("omitted/selected: wall=%s/%s SQL=%d/%d DBms=%.3f/%.3f bytes=%d/%d",
				without, with, identity.Extensions.Queries, full.Extensions.Queries,
				identity.Extensions.DBTime, full.Extensions.DBTime, smaller, larger)
		})
	}

	t.Run("visible post with its own room verdict", func(t *testing.T) {
		post := f.targets["L0 post"]
		const query = `query($post:UUID!){node(id:$post){id ... on Post{room{id}}}}`
		body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"post": post}})
		require.NoError(t, err)
		for _, role := range []string{"visitor", "member"} {
			caller := f.actors[role]
			require.True(t, f.answered(t, caller, post, "READ"))
			request := httptest.NewRequestWithContext(app.WithActor(t.Context(), caller), http.MethodPost, "/graphql", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			reply := httptest.NewRecorder()
			f.handler.ServeHTTP(reply, request)
			var answer struct {
				Data struct {
					Node struct {
						ID   uuid.UUID
						Room *struct{ ID uuid.UUID }
					}
				}
				Errors []json.RawMessage
			}
			require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &answer))
			require.Empty(t, answer.Errors, reply.Body.String())
			require.Equal(t, post, answer.Data.Node.ID)
			if f.answered(t, caller, comments, "READ") {
				require.NotNil(t, answer.Data.Node.Room)
				require.Equal(t, comments, answer.Data.Node.Room.ID)
			} else {
				require.Nil(t, answer.Data.Node.Room)
			}
		}
	})

	_, err := f.owner.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=
 read_field_privileges||ARRAY[ROW('lastMessageAt','DELETE')::authz_read_field_privilege]
 WHERE entity_type='room'`)
	require.NoError(t, err)
	require.False(t, f.answered(t, actor, updates, "DELETE"))
	denied, _, _ := read(t, "subtree", `... on Room { lastMessageAt }`)
	require.Len(t, denied.Errors, 2)
	for _, failure := range denied.Errors {
		require.Equal(t, "UNAVAILABLE", failure.Extensions.Code)
	}
	require.Equal(t, 2, denied.Extensions.Queries, "a denied summary adds no query")
}

// The client's route query, verbatim (client-web src/main/routing/urlResolver/native/NativeRouteResolution.v2.graphql).
const nativeRouteResolutionDocument = `# replaces: UrlResolver's entity/hierarchy facts, not its legacy layouts.
query NativeRouteResolution($url: String!) {
  resolve(url: $url) {
    matchedPrefix
    remainder
    state
    node {
      id
      entityType
      __typename
      ... on Space { kind depth }
    }
    ancestors {
      id
      entityType
      __typename
      ... on Space { kind depth }
    }
    closestReadable {
      id
      entityType
      __typename
      ... on Space { url }
    }
    space { id entityType kind depth }
    homepage { id }
  }
}
`

// The client's foundation query, verbatim (client-web src/core/foundation/NativeFoundation.v2.graphql).
const nativeFoundationDocument = `query V2Foundation($origin: String!, $resolveHomepage: Boolean!) {
  resolve(url: $origin) @include(if: $resolveHomepage) { homepage { id } }
  viewer {
    id
    actor {
      id
      actorType
      url
      about { displayName tagline facets(namespace: "profile", names: ["avatar"]) { namespace name value } }
      settings
      notificationPrefs
      ... on User { firstName lastName }
    }
    session { authenticated issuedAt fresh authMethods }
    language
    homeSpace { id url }
    # CurrentUserContext: one viewer document serves every current-user observer.
    account { id canCreate { kind allowed reason } entitlements { name limit usage } }
    platformRoles
    platformPrivileges
  }
}
`

// resolve(url) of a space target reads node, ancestors and the closest readable node through one keyed statement
// as visitor, member and platform; ancestors root first,
// never a hidden one nor any above it; the walk ends at the platform ("/") and terminates from level 2.
func TestReadRulesResolveClientRouteOverHTTPAsRuntime(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newReadRulesFixture(t)
	up := func(id uuid.UUID) (parent uuid.UUID) {
		require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, id).Scan(&parent))
		return parent
	}
	handle := func(id uuid.UUID) (h string) {
		require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, id).Scan(&h))
		return h
	}
	root, child, private := f.targets["L0 space"], f.targets["L1 space"], f.targets["L2 private space"]
	shown := up(f.targets["L2 private under public L1 under archived top"])
	hidden := up(shown)
	hiddenTerminal := up(f.targets["L2 private under public L1 under private top"])
	privateTop := up(hiddenTerminal)
	tx, err := f.runtime.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='anonymous' ORDER BY c.id LIMIT 1`, shown)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	l0 := "/" + handle(root)
	l1 := l0 + "/challenges/" + handle(child)
	l2 := l1 + "/opportunities/" + handle(private)
	type want struct {
		state     string
		node      uuid.UUID
		ancestors []uuid.UUID
		closest   uuid.UUID
		prefix    string
		remainder []string
	}
	notFound := want{state: "NOT_FOUND", remainder: []string{}}
	for _, test := range []struct {
		url   string
		wants map[string]want // visitor, member, platform
	}{
		{l0 + "/about", map[string]want{"visitor": {"OK", root, nil, root, l0, []string{"about"}}, "member": {"OK", root, nil, root, l0, []string{"about"}},
			"platform": {"OK", root, nil, root, l0, []string{"about"}}}},
		{l1, map[string]want{"visitor": {"OK", child, []uuid.UUID{root}, child, l1, []string{}}, "member": {"OK", child, []uuid.UUID{root}, child, l1, []string{}},
			"platform": {"OK", child, []uuid.UUID{root}, child, l1, []string{}}}},
		{l2, map[string]want{"visitor": {"FORBIDDEN", private, []uuid.UUID{root, child}, child, l2, []string{}},
			"member": {"OK", private, []uuid.UUID{root, child}, private, l2, []string{}}, "platform": {"OK", private, []uuid.UUID{root, child}, private, l2, []string{}}}},
		{"/" + handle(hidden) + "/challenges/" + handle(shown), map[string]want{"visitor": {"OK", shown, nil, shown, "/" + handle(hidden) + "/challenges/" + handle(shown), []string{}},
			"member":   {"OK", shown, nil, shown, "/" + handle(hidden) + "/challenges/" + handle(shown), []string{}},
			"platform": {"OK", shown, []uuid.UUID{hidden}, shown, "/" + handle(hidden) + "/challenges/" + handle(shown), []string{}}}},
		// a hidden terminal target answers exactly as a missing URL
		{"/" + handle(privateTop) + "/challenges/" + handle(hiddenTerminal), map[string]want{"visitor": notFound, "member": notFound,
			"platform": {"OK", hiddenTerminal, []uuid.UUID{privateTop}, hiddenTerminal, "/" + handle(privateTop) + "/challenges/" + handle(hiddenTerminal), []string{}}}},
		{"/unknown-" + uuid.NewString(), map[string]want{"visitor": notFound, "member": notFound, "platform": notFound}},
		{"/", map[string]want{"visitor": notFound, "member": notFound, "platform": notFound}},
	} {
		for _, actor := range []string{"visitor", "member", "platform"} {
			t.Run(fmt.Sprint(actor, " ", test.url), func(t *testing.T) {
				expected := test.wants[actor]
				type ref struct {
					ID       uuid.UUID
					Typename string `json:"__typename"`
					Kind     string
				}
				var result struct {
					Data *struct {
						Resolve struct {
							State                 string
							MatchedPrefix         *string
							Remainder             []string
							Node, ClosestReadable *ref
							Space, Homepage       *ref
							Ancestors             []ref
						}
					}
					Errors     []json.RawMessage
					Extensions struct {
						SQL int `json:"sqlQueries"`
					}
				}
				pages, keyed := f.trace.reads.Load(), f.trace.keyed.Load()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
				}))
				defer server.Close()
				body, err := json.Marshal(map[string]any{"query": nativeRouteResolutionDocument, "variables": map[string]any{"url": "https://platform.test" + test.url}})
				require.NoError(t, err)
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.Empty(t, result.Errors)
				statements := int64(1)
				if test.url == "/" {
					statements = 0 // the platform origin matches no route, so it reads nothing
				}
				require.Equal(t, pages+statements, f.trace.reads.Load(), "one statement")
				require.Equal(t, keyed+statements, f.trace.keyed.Load(), "the route uses the keyed statement")
				require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, nativeRouteResolutionDocument).MaxSQL)
				got := result.Data.Resolve
				require.Equal(t, expected.state, got.State)
				require.Equal(t, expected.remainder, got.Remainder)
				require.Nil(t, got.Homepage)
				if expected.state == "NOT_FOUND" {
					require.Nil(t, got.MatchedPrefix)
					require.Nil(t, got.Node)
					require.Nil(t, got.ClosestReadable)
					require.Nil(t, got.Space)
					require.Empty(t, got.Ancestors)
					return
				}
				require.Equal(t, expected.prefix, *got.MatchedPrefix)
				require.Equal(t, ref{expected.node, "Space", "SPACE"}, *got.Node)
				require.Equal(t, expected.node, got.Space.ID)
				require.Equal(t, expected.closest, got.ClosestReadable.ID)
				ancestors := []uuid.UUID{}
				for _, a := range got.Ancestors {
					require.Equal(t, "Space", a.Typename)
					ancestors = append(ancestors, a.ID)
				}
				require.Equal(t, append([]uuid.UUID{}, expected.ancestors...), ancestors)
			})
		}
	}
	// "can I read this space": the narrowest
	// selection, 59 CPU-seconds on the old reader, answers through one ReadSubtreePage within the resolve and node rows.
	for _, test := range []struct {
		name, url string
		id        uuid.UUID
		read      map[string]bool
	}{
		{"top-level", l0, root, map[string]bool{"visitor": true, "member": true}},
		{"subspace", l1, child, map[string]bool{"visitor": true, "member": true}},
		{"private level 2", l2, private, map[string]bool{"visitor": false, "member": true}},
	} {
		for _, actor := range []string{"visitor", "member"} {
			for _, request := range []struct{ query, field string }{
				{`query($url:String!){resolve(url:$url){space{can{read}}}}`, "resolve"},
				{`query($id:UUID!){node(id:$id){... on Space{can{read}}}}`, "node"},
			} {
				t.Run(fmt.Sprint("can read ", request.field, " ", test.name, " ", actor), func(t *testing.T) {
					var result struct {
						Data       map[string]map[string]any
						Errors     []json.RawMessage
						Extensions struct {
							SQL int `json:"sqlQueries"`
						}
					}
					pages := f.trace.reads.Load()
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
					}))
					defer server.Close()
					variables := map[string]any{"url": "https://platform.test" + test.url}
					if request.field == "node" {
						variables = map[string]any{"id": test.id}
					}
					body, err := json.Marshal(map[string]any{"query": request.query, "variables": variables})
					require.NoError(t, err)
					response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
					require.NoError(t, err)
					defer func() { require.NoError(t, response.Body.Close()) }()
					require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
					require.Empty(t, result.Errors)
					require.Equal(t, pages+1, f.trace.reads.Load(), "one statement")
					require.Positive(t, result.Extensions.SQL)
					require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, request.query).MaxSQL)
					space := result.Data[request.field]
					if request.field == "resolve" {
						space = space["space"].(map[string]any)
					}
					require.Equal(t, test.read[actor], space["can"].(map[string]any)["read"])
				})
			}
		}
	}
	// Timing (the old read of a public top space ran past 12 s): five warmups and fifty measured HTTP resolves
	// of the level-2 URL, the deepest ancestor chain, per actor, within the resolve budget row.
	testkit.AnalyzeBeforeBudget(t, f.runtime)
	for _, actor := range []string{"visitor", "member", "platform"} {
		t.Run("budget "+actor, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
			}))
			defer server.Close()
			payload, err := json.Marshal(map[string]any{"query": nativeRouteResolutionDocument, "variables": map[string]any{"url": "https://platform.test" + l2}})
			require.NoError(t, err)
			samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
			for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
				start := time.Now()
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(payload))
				require.NoError(t, err)
				var result struct {
					Data *struct {
						Resolve struct{ Node *struct{ ID uuid.UUID } }
					}
					Errors     []json.RawMessage
					Extensions struct {
						SQL      int `json:"sqlQueries"`
						Controls int `json:"sqlControls"`
					}
				}
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.NoError(t, response.Body.Close())
				elapsed := time.Since(start)
				require.Empty(t, result.Errors)
				require.Equal(t, private, result.Data.Resolve.Node.ID)
				samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, SQLControls: result.Extensions.Controls, Elapsed: elapsed})
			}
			testkit.AssertBudget(t, nativeRouteResolutionDocument, "level-2 space URL; "+actor, samples)
		})
	}
}

// Today's read keeps the custom-host and non-space shapes of resolve, and the client's foundation query
// resolves its absolute platform origin through the first statement only, as a visitor and as a registered viewer.
func TestReadRulesResolveTodaysReadShapesOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	var rootHandle string
	root := f.targets["L0 space"]
	require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, root).Scan(&rootHandle))
	l0 := "/" + rootHandle
	// Today's read keeps two shapes: a custom host goes straight to it, and a disclosed non-space
	// canonical match (a post) reaches it after the first statement; the client's V2Foundation resolves its absolute
	// platform origin through the first statement only (homepage null), or leaves resolve out when it does not ask.
	tx, err := f.runtime.Begin(t.Context())
	require.NoError(t, err)
	postHandle := "rules-post-" + uuid.NewString()[:8]
	_, err = tx.Exec(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types) VALUES(create_entity_with_profile('post',$1,$2,'Handled post',NULL,NULL,$3),'text',ARRAY['post'])`,
		root, postHandle, f.actors["admin"].Requester)
	require.NoError(t, err)
	// A declared homepage namespace is an independent hub on the admin's account.
	subdomain := "rules" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	var hub uuid.UUID
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO innovation_hub(id,subdomain) VALUES(create_entity_with_profile('innovation_hub',
 (SELECT e.id FROM entity e WHERE e.parent_id=$1 AND e.entity_type='account'),$2,'Rules hub',NULL,NULL,$1),$2) RETURNING id`,
		f.actors["admin"].Requester, subdomain).Scan(&hub))
	require.NoError(t, tx.Commit(t.Context()))
	member, core := f.actors["member"].Requester, uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	tx, err = f.runtime.Begin(t.Context())
	require.NoError(t, err)
	for _, statement := range []string{`SELECT set_config('app.actor',$2::text,true),set_config('app.requester',$2::text,true),$1::uuid`,
		`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by) SELECT $1::uuid,id,'{"language":"nl"}',$2::uuid FROM attribute_type WHERE namespace='core' AND name='user_settings'`} {
		_, err = tx.Exec(t.Context(), statement, member, core)
		require.NoError(t, err, statement)
	}
	require.NoError(t, tx.Commit(t.Context()))
	send := func(query string, variables map[string]any, actors ...string) (data map[string]any, codes []string, sql, pages int64) {
		var result struct {
			Data   map[string]any
			Errors []struct {
				Extensions struct{ Code string }
			}
			Extensions struct {
				SQL int64 `json:"sqlQueries"`
			}
		}
		before := f.trace.reads.Load()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor := f.actors["visitor"]
			if len(actors) > 0 {
				actor = f.actors[actors[0]]
			}
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
		}))
		defer server.Close()
		body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return result.Data, codes, result.Extensions.SQL, f.trace.reads.Load() - before
	}
	// Host and path resolution use the same node read, with the hub carried by homepage for the foundation.
	hostOrigin := "https://" + subdomain + ".platform.test/"
	data, codes, sql, pages := send(nativeRouteResolutionDocument, map[string]any{"url": hostOrigin})
	t.Logf("declared host: codes %v, SQL %d, page statements %d", codes, sql, pages)
	require.Empty(t, codes)
	route := data["resolve"].(map[string]any)
	require.Equal(t, "OK", route["state"])
	require.Equal(t, hub.String(), route["node"].(map[string]any)["id"])
	require.Equal(t, hub.String(), route["homepage"].(map[string]any)["id"])
	require.Equal(t, int64(1), pages)
	data, codes, sql, pages = send(nativeFoundationDocument, map[string]any{"origin": hostOrigin, "resolveHomepage": true})
	t.Logf("V2Foundation on the declared host: codes %v, SQL %d, page statements %d", codes, sql, pages)
	require.Empty(t, codes)
	require.Equal(t, hub.String(), data["resolve"].(map[string]any)["homepage"].(map[string]any)["id"])
	// Imported public hubs are parented to the organization's account and keep their own subdomain.
	var organization, hostingAccount, importedHub uuid.UUID
	orgHandle, importedHost := "org-"+subdomain, "imported-"+subdomain
	require.NoError(t, f.owner.QueryRow(t.Context(), `SELECT (g->>'organization_id')::uuid,(g->>'account_id')::uuid
 FROM (SELECT create_organization($1,'Imported hub host',p_created_by=>$2,p_creator_roles=>true) g) x`,
		orgHandle, f.actors["admin"].Requester).Scan(&organization, &hostingAccount))
	// Imported organization faces can lack a handle even while their hub has a public subdomain.
	_, err = f.owner.Exec(t.Context(), `UPDATE entity SET handle=NULL WHERE id=$1`, organization)
	require.NoError(t, err)
	require.NoError(t, f.owner.QueryRow(t.Context(), `INSERT INTO innovation_hub(id,subdomain,listed,discovery_scope)
 VALUES(create_entity_with_profile('innovation_hub',$1,$2,'Imported public hub',NULL,NULL,$3),$4,true,'public') RETURNING id`,
		hostingAccount, "page-"+subdomain, f.actors["admin"].Requester, importedHost).Scan(&importedHub))
	importedOrigin := "https://" + importedHost + ".platform.test/"
	homeOnly := `query($url:String!){resolve(url:$url){state homepage{id}}}`
	for _, actor := range []string{"visitor", "member", "admin", "support"} {
		data, codes, _, pages = send(homeOnly, map[string]any{"url": importedOrigin}, actor)
		require.Empty(t, codes, actor)
		require.Equal(t, map[string]any{"state": "OK", "homepage": map[string]any{"id": importedHub.String()}}, data["resolve"], actor)
		require.Equal(t, int64(1), pages, actor)
	}
	withAncestors := `query($url:String!){resolve(url:$url){state homepage{id} ancestors{id __typename}}}`
	data, codes, _, _ = send(withAncestors, map[string]any{"url": importedOrigin}, "admin")
	require.Empty(t, codes)
	require.Contains(t, data["resolve"].(map[string]any)["ancestors"], map[string]any{"id": organization.String(), "__typename": "Organization"})

	data, codes, sql, pages = send(nativeRouteResolutionDocument, map[string]any{"url": "https://elsewhere.platform.test" + l0})
	t.Logf("custom host: codes %v, SQL %d, page statements %d", codes, sql, pages)
	require.Empty(t, codes)
	require.Equal(t, "NOT_FOUND", data["resolve"].(map[string]any)["state"], "an undeclared host namespace")
	require.Zero(t, pages, "an undeclared host reads no page")
	data, codes, sql, pages = send(nativeRouteResolutionDocument, map[string]any{"url": "https://platform.test" + l0 + "/collaboration/" + postHandle})
	t.Logf("non-space canonical match: codes %v, SQL %d, page statements %d", codes, sql, pages)
	require.Equal(t, int64(1), pages, "the first statement finds a post")
	require.Empty(t, codes, "a visible post target is served with its containing space")
	route = data["resolve"].(map[string]any)
	require.Equal(t, "post", route["node"].(map[string]any)["entityType"])
	require.Equal(t, root.String(), route["space"].(map[string]any)["id"], "the post's containing space")
	for _, viewer := range []string{"visitor", "member"} {
		for _, resolveHomepage := range []bool{true, false} {
			faceReads := f.trace.viewer.Load()
			data, codes, sql, pages = send(nativeFoundationDocument, map[string]any{"origin": "https://platform.test/", "resolveHomepage": resolveHomepage}, viewer)
			t.Logf("V2Foundation %s resolveHomepage=%v: SQL %d, page statements %d", viewer, resolveHomepage, sql, pages)
			require.Empty(t, codes)
			require.NotNil(t, data["viewer"])
			resolved, present := data["resolve"]
			require.Equal(t, resolveHomepage, present)
			if resolveHomepage {
				require.Equal(t, map[string]any{"homepage": nil}, resolved)
			}
			viewerStatements := int64(0) // the platform origin reads nothing; a visitor's viewer reads nothing
			if viewer == "member" {
				viewerStatements = 1 // the member's actor face
			}
			require.Equal(t, viewerStatements, pages)
			require.Equal(t, faceReads+viewerStatements, f.trace.viewer.Load(), "Foundation uses its actor face statement")
			if viewer == "member" {
				require.Equal(t, "nl", data["viewer"].(map[string]any)["language"], "a registered viewer reads its own settings")
				require.Equal(t, int64(4), sql, "one bound session: the face, the account, the platform roles and privileges")
			}
		}
	}
	t.Run("named_user", func(t *testing.T) {
		const face = `query NamedUserRoute($url: String!) {
		  resolve(url:$url) {
		    matchedPrefix state remainder
		    node { id entityType ... on User { about { displayName } email } }
		  }
		}`
		var handle, email string
		require.NoError(t, f.owner.QueryRow(t.Context(), `SELECT e.handle, u.email FROM entity e JOIN "user" u USING(id) WHERE e.id=$1`, member).Scan(&handle, &email))
		prefix := "/user/" + handle
		path := prefix + "/settings/profile"
		read := func(document, url, actor string) map[string]any {
			data, codes, sql, pages := send(document, map[string]any{"url": url}, actor)
			require.Empty(t, codes)
			require.Equal(t, int64(1), pages)
			require.LessOrEqual(t, sql, int64(testkit.Budget(t, document).MaxSQL))
			require.NotNil(t, data["resolve"])
			return data["resolve"].(map[string]any)
		}
		native := read(nativeRouteResolutionDocument, path, "member")
		require.Equal(t, member.String(), native["node"].(map[string]any)["id"], "the client's identity-only actor selection")
		for _, test := range []struct {
			actor, state string
			email        any
		}{
			{"member", "OK", email},
			{"visitor", "FORBIDDEN", nil},
		} {
			route := read(face, path, test.actor)
			require.Equal(t, test.state, route["state"])
			require.Equal(t, prefix, route["matchedPrefix"])
			require.Equal(t, []any{"settings", "profile"}, route["remainder"])
			require.Equal(t, map[string]any{"id": member.String(), "entityType": "user",
				"about": map[string]any{"displayName": "Member"}, "email": test.email}, route["node"])
		}

		// The shipped user face is public. Cap the type only in this fixture
		// so a structurally resolvable handle exercises the denied face.
		_, err := f.owner.Exec(t.Context(), `UPDATE entity_type_config SET privilege_ceiling='{}' WHERE entity_type='user'`)
		require.NoError(t, err)
		f.runtime.Reset() // type-level rules are built once per backend: ask on fresh ones
		var structural uuid.UUID
		require.NoError(t, f.owner.QueryRow(t.Context(), `SELECT id FROM entity_by_path($1) ORDER BY depth DESC LIMIT 1`,
			[]string{"user", handle, "settings", "profile"}).Scan(&structural))
		require.Equal(t, member, structural)
		hidden := read(face, path, "visitor")
		require.Equal(t, read(face, "/user/unknown-"+uuid.NewString()+"/settings/profile", "visitor"), hidden)
		require.Equal(t, map[string]any{"state": "NOT_FOUND", "node": nil, "matchedPrefix": nil, "remainder": []any{}}, hidden)
	})
}

// The client's Subspaces dialog query, verbatim (client-web src/domain/space/queries/NativeSubspaces.v2.graphql).
const nativeSubspacesDocument = `fragment NativeSubspaceCard on Space {
  id
  url
  status
  isContentPublic
  pinned
  tags
  about {
    displayName
    tagline
    facets(namespace: "profile", names: ["avatar", "card"]) { namespace name value }
  }
  membership { roles }
  can { read }
  leads {
    id
    actorType
    about {
      displayName
      facets(namespace: "profile", names: ["avatar"]) { namespace name value }
    }
  }
}

query NativeSubspaces($root: UUID!, $first: Int!, $after: String) {
  node(id: $root) {
    id
    entityType
    ... on Space {
      settings
    }
  }
  spaces(filter: { parent: $root, kind: SPACE }, first: $first, after: $after) {
    edges {
      cursor
      node {
        ...NativeSubspaceCard
      }
    }
    pageInfo { hasNextPage endCursor }
    totalCount
  }
}
`

// The space About page answers through the subtree statement (cut 1; the old reader faulted on both shapes) for the
// bootstrap's eco1, made by core's own bootstrap, and for a synthetic target-shape space written with the statements of
// cmd/importer/spaces/graph_write.sql:1-19 (the real import is cmd/core/imported_query_matrix_test.go, group D), as visitor
// and member: data, never an error, in one ReadSubtreePage, with the About values the client renders
// (CrdSpaceAboutPage.tsx:35-44) at their READ_META tier.
// spaceDialogFixture is core's own bootstrap (eco1) plus a synthetic target-shape parent written with the statements of
// cmd/importer/spaces/graph_write.sql:1-19 (the real import is cmd/core/imported_query_matrix_test.go, group D), its child
// spaces, a post and a lead, and a public space under a private top that none of the dialog's actors can see.
type spaceDialogFixture struct {
	pool                                                       *pgxpool.Pool
	handler                                                    http.Handler
	trace                                                      *nodeAboutTrace
	actors                                                     map[string]app.ActorContext
	eco1, imported, member, lead, hiddenParent                 uuid.UUID
	pinnedFirst, pinnedSecond, unpinnedLowOrder, unpinnedAlpha uuid.UUID
	tieFirst, tieSecond, privateTop, owner                     uuid.UUID
}

func newSpaceDialogFixture(t *testing.T) *spaceDialogFixture {
	t.Helper()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	configuration := owner.Config().Copy()
	trace := &nodeAboutTrace{}
	configuration.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := registeredStore(t, pgscope.New(pool))
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NoError(t, bootstrap.Run(ctx, store,
		config.Bootstrap{DefaultFlowStates: []string{"Backlog", "In progress", "Review", "Done"}}, core, zaptest.NewLogger(t)))
	var eco1, member, account uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='space' AND handle='eco1'`).Scan(&eco1))
	imported := uuid.Must(uuid.NewV7())
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'About','Member','About member') g) x`, uuid.NewString()+"@example.test").Scan(&member, &account))
	// the importer's own creator marker exists only in an import run; the member stands in as the recorded creator
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,handle,created_by) VALUES($1::uuid,'space',platform_id(),'imported-'||$1::uuid::text,$2)`, imported, member)
	require.NoError(t, err)
	for _, statement := range []string{
		`INSERT INTO space(id,account_id,sort_order,pinned,settings,updated_at) VALUES($1,$2,0,false,'{"sort_mode":"alphabetical"}',now())`,
		`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT $1,'space',f.fact_id,COALESCE(CASE f.fact_id::text
 WHEN 'parent_rights_policy' THEN ROW('string',NULL,NULL,'inherit')::authz_scalar WHEN 'visibility' THEN ROW('string',NULL,NULL,'active')::authz_scalar END,f.default_value)
 FROM fact_type f WHERE f.entity_type='space' AND (f.fact_id::text IN ('parent_rights_policy','visibility') OR f.default_value IS NOT NULL)`,
		`INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'host')`,
		`INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size) SELECT $1,c.default_allowed_mime,
 (c.options#>>'{storage,default_bucket,max_file_size}')::bigint FROM entity_type_config c WHERE c.entity_type='space'`,
		`INSERT INTO profile(entity_id,entity_type,display_name,tagline,description) VALUES($1,'space','Imported space','Imported tagline','Imported description')`,
	} {
		args := []any{imported}
		if strings.Contains(statement, "$2") {
			args = append(args, account)
		}
		_, err = tx.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member')`, member, eco1, imported)
	require.NoError(t, err)
	// The Subspaces dialog's children under the imported parent: two pinned with sort_order against their names, two
	// unpinned (one with the lowest sort_order) and a post, which a space list never counts; a lead of the parent leads A.
	var lead uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Dialog','Lead','Dialog lead')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&lead))
	child := func(parent uuid.UUID, name string, pinned bool, order int) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,'{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$4)`, parent, "dialog-"+uuid.NewString(), name, member).Scan(&id))
		_, err := tx.Exec(ctx, `UPDATE space SET pinned=$2,sort_order=$3 WHERE id=$1`, id, pinned, order)
		require.NoError(t, err)
		return id
	}
	pinnedSecond, pinnedFirst := child(imported, "Charlie", true, 2), child(imported, "Delta", true, 1)
	unpinnedLowOrder, unpinnedAlpha := child(imported, "Bravo", false, 0), child(imported, "Alpha", false, 5)
	// a pinned tie: sort_order then id, never the name (client sortBySortOrder.ts:10-24)
	tieFirst := child(imported, "Zed", true, 3)
	tieSecond := child(imported, "Aaron", true, 3)
	_, err = tx.Exec(ctx, `INSERT INTO post(id,content_kind,allowed_response_types) VALUES(create_entity_with_profile('post',$1,NULL,'Dialog post',NULL,NULL,$2),'text',ARRAY['post'])`, imported, member)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'lead'),($1,$3,'lead')`, lead, imported, pinnedSecond)
	require.NoError(t, err)
	var privateTop, hiddenParent, stranger, strangerAccount uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Dialog','Owner','Dialog owner') g) x`, uuid.NewString()+"@example.test").Scan(&stranger, &strangerAccount))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Dialog private top','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`,
		"dialog-"+uuid.NewString(), strangerAccount, stranger).Scan(&privateTop))
	for _, parent := range []*uuid.UUID{&privateTop, &hiddenParent} {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Under the private top','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$3)`,
			*parent, "dialog-"+uuid.NewString(), stranger).Scan(&id))
		if parent == &privateTop {
			hiddenParent = id
		}
	}
	require.NoError(t, tx.Commit(ctx))
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store}}}}), true, false)
	return &spaceDialogFixture{pool: pool, handler: handler, trace: trace, eco1: eco1, imported: imported, member: member, lead: lead,
		tieFirst: tieFirst, tieSecond: tieSecond, privateTop: privateTop, owner: stranger,
		hiddenParent: hiddenParent, pinnedFirst: pinnedFirst, pinnedSecond: pinnedSecond, unpinnedLowOrder: unpinnedLowOrder, unpinnedAlpha: unpinnedAlpha,
		actors: map[string]app.ActorContext{"visitor": {Anonymous: true}, "member": {Requester: member, Effective: member}, "lead": {Requester: lead, Effective: lead}}}
}

// stored is a space's core.space_settings value as written.
// stored is Space.settings as served: the core.space_settings value and, as flat
// fact-id keys, the seven settings facts as the evaluator reads them (the space's row, else the type default).
func (f *spaceDialogFixture) stored(t *testing.T, id uuid.UUID) (settings map[string]any) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT s.settings||COALESCE((SELECT jsonb_object_agg(t.fact_id,
	  COALESCE(to_jsonb((COALESCE(v.value,t.default_value)).boolean_value),to_jsonb((COALESCE(v.value,t.default_value)).string_value)))
	 FROM fact_type t LEFT JOIN entity_fact v ON v.entity_id=s.id AND v.fact_id=t.fact_id
	 WHERE t.entity_type='space' AND (COALESCE(v.value,t.default_value)).kind IS NOT NULL AND t.fact_id::text IN ('allow_callouts','allow_guests',
	  'allow_platform_support_as_admin','allow_subspaces','inherit_membership','membership_policy','subspace_invites')),'{}')
	 FROM space s WHERE s.id=$1`, id).Scan(&settings))
	return settings
}

func TestNodeSpaceAboutClientPageOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	handler, trace, eco1, imported, member := f.handler, f.trace, f.eco1, f.imported, f.member
	for _, space := range []struct {
		name, url string
		about     [3]*string // displayName, tagline, description
		id        uuid.UUID
	}{{"bootstrap eco1", "/eco1", [3]*string{new("Default Space"), new("An empty space to be populated"), nil}, eco1},
		{"imported", "/imported-" + imported.String(), [3]*string{new("Imported space"), new("Imported tagline"), new("Imported description")}, imported}} {
		for actor, context := range map[string]app.ActorContext{"visitor": {Anonymous: true}, "member": {Requester: member, Effective: member}} {
			t.Run(space.name+"/"+actor, func(t *testing.T) {
				var result testkit.SpaceAboutResponse
				pages := trace.reads.Load()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), context)))
				}))
				defer server.Close()
				body, err := json.Marshal(map[string]any{"query": testkit.NativeSpaceAboutDocument, "variables": map[string]any{"id": space.id}})
				require.NoError(t, err)
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				result.RequireTopSpace(t, space.id, space.url, space.about)
				require.Equal(t, pages+1, trace.reads.Load(), "one statement")
			})
		}
	}
}

// The client's whole Subspaces dialog (both halves) as visitor, member and lead, in both sort modes.
func TestSubspacesClientDialogOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	pool, handler, trace, eco1, imported, lead, hiddenParent, pinnedFirst, pinnedSecond, unpinnedLowOrder, unpinnedAlpha, actors := f.pool, f.handler, f.trace, f.eco1, f.imported, f.lead, f.hiddenParent, f.pinnedFirst, f.pinnedSecond, f.unpinnedLowOrder, f.unpinnedAlpha, f.actors
	stored := func(id uuid.UUID) map[string]any { return f.stored(t, id) }
	// The client's whole Subspaces dialog (both halves): node(root){settings}, the space's core.space_settings value with
	// its settings facts as flat fact-id keys at its declared tier (READ as seeded); and spaces(filter: {parent, kind: SPACE}), the parent's child
	// spaces in its sort_mode through the same statement, totalCount null, a hidden or unknown parent the empty list.
	alphabetical := []uuid.UUID{pinnedFirst, pinnedSecond, f.tieFirst, f.tieSecond, unpinnedAlpha, unpinnedLowOrder}
	custom := []uuid.UUID{unpinnedLowOrder, pinnedFirst, pinnedSecond, f.tieFirst, f.tieSecond, unpinnedAlpha}
	for _, mode := range []string{"alphabetical", "custom"} {
		if mode == "custom" {
			_, err := pool.Exec(ctx, `UPDATE space SET settings='{"sort_mode":"custom"}' WHERE id=$1`, imported)
			require.NoError(t, err)
		}
		for _, target := range []struct {
			name     string
			id       uuid.UUID
			children []uuid.UUID
			shown    func(actor string) bool // node(root) answers
			readable func(actor string) bool // the actor holds READ on the parent, so its settings show
		}{
			{"bootstrap eco1", eco1, []uuid.UUID{}, func(string) bool { return true }, func(actor string) bool { return actor == "member" }},
			{"imported " + mode, imported, map[string][]uuid.UUID{"alphabetical": alphabetical, "custom": custom}[mode],
				func(string) bool { return true }, func(string) bool { return true }},
			{"hidden parent", hiddenParent, []uuid.UUID{}, func(string) bool { return false }, func(string) bool { return false }},
			{"unknown parent", uuid.New(), []uuid.UUID{}, func(string) bool { return false }, func(string) bool { return false }},
		} {
			for actor, context := range actors {
				t.Run("subspaces "+target.name+"/"+actor, func(t *testing.T) {
					var result struct {
						Data *struct {
							Node *struct {
								ID       uuid.UUID
								Settings map[string]any
							}
							Spaces struct {
								Edges []struct {
									Cursor string
									Node   struct {
										ID    uuid.UUID
										Leads []struct{ ID uuid.UUID }
									}
								}
								PageInfo   struct{ HasNextPage bool }
								TotalCount *int
							}
						}
						Errors     []json.RawMessage
						Extensions struct {
							SQL int `json:"sqlQueries"`
						}
					}
					statements := trace.reads.Load()
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), context)))
					}))
					defer server.Close()
					body, err := json.Marshal(map[string]any{"query": nativeSubspacesDocument, "variables": map[string]any{"root": target.id, "first": 20}})
					require.NoError(t, err)
					response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
					require.NoError(t, err)
					defer func() { require.NoError(t, response.Body.Close()) }()
					require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
					require.Empty(t, result.Errors)
					t.Logf("SQL whole operation %d, page statements %d", result.Extensions.SQL, trace.reads.Load()-statements)
					require.Equal(t, statements+2, trace.reads.Load(), "one page statement for node, one for the list")
					require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, nativeSubspacesDocument).MaxSQL)
					switch {
					case !target.shown(actor):
						require.Nil(t, result.Data.Node)
					case target.readable(actor):
						require.Equal(t, stored(target.id), result.Data.Node.Settings, "core.space_settings and the settings facts, flat")
					default:
						require.Nil(t, result.Data.Node.Settings, "settings are READ-tier")
					}
					listed := make([]uuid.UUID, 0, len(result.Data.Spaces.Edges))
					for _, edge := range result.Data.Spaces.Edges {
						listed = append(listed, edge.Node.ID)
						if edge.Node.ID == pinnedSecond {
							require.Contains(t, edge.Node.Leads, struct{ ID uuid.UUID }{lead})
						}
					}
					require.Equal(t, target.children, listed)
					require.False(t, result.Data.Spaces.PageInfo.HasNextPage)
					require.Nil(t, result.Data.Spaces.TotalCount)
				})
			}
		}
	}
}

// A subspace list needs a Space parent the viewer READs (legacy), decided before the walk:
// the private top's sixteen children are not listed for its face-only visitor, even at first 1, where walking them would
// spend the visit budget (7(first+1) = 14), and are listed for its owner, each child keeping its own verdict.
func TestSubspacesNeedTheParentsReadOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	var children []uuid.UUID // fifteen new children and the fixture's one
	require.NoError(t, tx.QueryRow(ctx, `SELECT array_agg(create_space_graph($1,'dialog-'||gen_random_uuid(),'Child '||n,'{"allow_subspaces":false,
 "allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$2))
 ||$3::uuid FROM generate_series(1,15) n`, f.privateTop, f.owner, f.hiddenParent).Scan(&children))
	require.NoError(t, tx.Commit(ctx))
	for _, c := range []struct {
		actor    string
		context  app.ActorContext
		first    int
		expected []uuid.UUID
	}{
		{"visitor", app.ActorContext{Anonymous: true}, 1, []uuid.UUID{}},
		{"visitor", app.ActorContext{Anonymous: true}, 20, []uuid.UUID{}},
		{"owner", app.ActorContext{Requester: f.owner, Effective: f.owner}, 20, children},
	} {
		var result struct {
			Data *struct {
				Node   *struct{ ID uuid.UUID }
				Spaces struct {
					Edges []struct{ Node struct{ ID uuid.UUID } }
				}
			}
			Errors     []map[string]any
			Extensions struct {
				SQL int `json:"sqlQueries"`
			}
		}
		statements := f.trace.reads.Load()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), c.context)))
		}))
		body, err := json.Marshal(map[string]any{"query": nativeSubspacesDocument, "variables": map[string]any{"root": f.privateTop, "first": c.first}})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		require.NoError(t, response.Body.Close())
		server.Close()
		require.Empty(t, result.Errors, c.actor)
		listed := make([]uuid.UUID, 0, len(result.Data.Spaces.Edges))
		for _, edge := range result.Data.Spaces.Edges {
			listed = append(listed, edge.Node.ID)
		}
		t.Logf("%s first %d: SQL whole operation %d, %d listed", c.actor, c.first, result.Extensions.SQL, len(listed))
		require.Equal(t, f.privateTop, result.Data.Node.ID, "the parent's face is shown to both")
		require.ElementsMatch(t, c.expected, listed, c.actor)
		require.Equal(t, statements+2, f.trace.reads.Load(), "one page statement for node, one for the list")
		require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, nativeSubspacesDocument).MaxSQL)
	}
}

// Cut 1 serves the subspace list as one complete page.
func TestSubspacesContinueInTheParentsOrderOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	type page struct {
		codes  []string
		ids    []uuid.UUID
		reads  map[uuid.UUID]bool
		cursor *string
		next   bool
	}
	// one spaces operation as an actor: its codes, listed ids with can.read, end cursor and the page statements it ran
	query := func(actor, document string, variables map[string]any) (page, int64) {
		var result struct {
			Data *struct {
				Spaces *struct {
					Edges []struct {
						Node struct {
							ID  uuid.UUID
							Can struct{ Read bool }
						}
					}
					PageInfo struct {
						HasNextPage bool
						EndCursor   *string
					}
				}
			}
			Errors []struct {
				Extensions struct{ Code string }
			}
		}
		before := f.trace.reads.Load()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
		}))
		defer server.Close()
		body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		out := page{reads: map[uuid.UUID]bool{}}
		for _, e := range result.Errors {
			out.codes = append(out.codes, e.Extensions.Code)
		}
		if result.Data != nil && result.Data.Spaces != nil {
			for _, edge := range result.Data.Spaces.Edges {
				out.ids, out.reads[edge.Node.ID] = append(out.ids, edge.Node.ID), edge.Node.Can.Read
			}
			out.cursor, out.next = result.Data.Spaces.PageInfo.EndCursor, result.Data.Spaces.PageInfo.HasNextPage
		}
		return out, f.trace.reads.Load() - before
	}
	as := func(actor string, variables map[string]any) (page, int64) {
		return query(actor, nativeSubspacesDocument, variables)
	}
	post := func(variables map[string]any) (page, int64) { return as("member", variables) }
	alphabetical := []uuid.UUID{f.pinnedFirst, f.pinnedSecond, f.tieFirst, f.tieSecond, f.unpinnedAlpha, f.unpinnedLowOrder}
	whole, statements := post(map[string]any{"root": f.imported, "first": 20})
	require.Empty(t, whole.codes)
	require.Equal(t, alphabetical, whole.ids)
	require.False(t, whole.next)
	require.Equal(t, int64(2), statements, "the node half and the list, one page statement each")
	// paging by two continues in the parent's order and equals the whole list
	paged := make([]uuid.UUID, 0, len(alphabetical))
	var cursor *string
	for range 3 {
		variables := map[string]any{"root": f.imported, "first": 2}
		if cursor != nil {
			variables["after"] = *cursor
		}
		next, statements := post(variables)
		require.Empty(t, next.codes)
		require.Len(t, next.ids, 2)
		require.Equal(t, int64(2), statements)
		paged, cursor = append(paged, next.ids...), next.cursor
		require.Equal(t, len(paged) < len(alphabetical), next.next)
	}
	require.Equal(t, alphabetical, paged)
	first, _ := post(map[string]any{"root": f.imported, "first": 2})
	// the same parent switched to CUSTOM refuses the ALPHABETICAL cursor; switched back, it continues
	setMode := func(mode string) {
		_, err := f.pool.Exec(ctx, `UPDATE space SET settings=jsonb_set(settings,'{sort_mode}',to_jsonb($2::text)) WHERE id=$1`, f.imported, mode)
		require.NoError(t, err)
	}
	setMode("custom")
	switched, _ := post(map[string]any{"root": f.imported, "first": 2, "after": *first.cursor})
	require.Equal(t, []string{"VALIDATION"}, switched.codes, "an ALPHABETICAL cursor under CUSTOM")
	custom, _ := post(map[string]any{"root": f.imported, "first": 20})
	require.Equal(t, []uuid.UUID{f.unpinnedLowOrder, f.pinnedFirst, f.pinnedSecond, f.tieFirst, f.tieSecond, f.unpinnedAlpha}, custom.ids)
	setMode("alphabetical")
	resumed, _ := post(map[string]any{"root": f.imported, "first": 2, "after": *first.cursor})
	require.Empty(t, resumed.codes)
	require.Equal(t, alphabetical[2:4], resumed.ids)
	// a private child keeps its face card under the parent filter, as legacy shows a private subspace as a locked card
	// (the parent read_meta_filter): the visitor's cursor at it continues
	visitor, _ := as("visitor", map[string]any{"root": f.imported, "first": 2})
	require.Equal(t, alphabetical[:2], visitor.ids)
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'closed')::authz_scalar WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, f.pinnedSecond)
	require.NoError(t, err)
	continued, _ := as("visitor", map[string]any{"root": f.imported, "first": 2, "after": *visitor.cursor})
	require.Empty(t, continued.codes, "a private cursor row keeps its face")
	require.Equal(t, alphabetical[2:4], continued.ids)
	faces, _ := as("visitor", map[string]any{"root": f.imported, "first": 20})
	require.Equal(t, alphabetical, faces.ids)
	for _, id := range alphabetical {
		require.Equal(t, id != f.pinnedSecond, faces.reads[id], "the private child is read at its face only")
	}
	// the face card takes its slot: paging the visitor by one equals its whole list
	byOne := make([]uuid.UUID, 0, len(alphabetical))
	for next := (page{next: true}); next.next; {
		variables := map[string]any{"root": f.imported, "first": 1}
		if next.cursor != nil {
			variables["after"] = *next.cursor
		}
		next, _ = as("visitor", variables)
		require.Empty(t, next.codes)
		byOne = append(byOne, next.ids...)
	}
	require.Equal(t, alphabetical, byOne)
	// a cursor binds its actor and its filter
	otherActor, _ := as("visitor", map[string]any{"root": f.imported, "first": 2, "after": *first.cursor})
	require.Equal(t, []string{"VALIDATION"}, otherActor.codes, "the member's cursor for the visitor")
	otherParent, _ := post(map[string]any{"root": f.eco1, "first": 2, "after": *first.cursor})
	require.Equal(t, []string{"VALIDATION"}, otherParent.codes, "another parent's cursor")
	for _, after := range []string{"not-a-cursor"} {
		refused, statements := post(map[string]any{"root": f.imported, "first": 2, "after": after})
		require.Equal(t, []string{"VALIDATION"}, refused.codes)
		require.Zero(t, statements, "a malformed cursor refuses the whole operation before any root reads")
	}
	// a cursor row revoked by its verdict refuses the cursor. The witness moved off the subspaces (a
	// child keeps its face wherever its parent is read) to the top level in ACTIVE and ARCHIVED, where an archived root
	// stays a candidate and the visitor holds neither READ nor its face (rows 115/118 need an active, demo or inactive root)
	const roots = `query($first:Int!,$after:String){spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE,ARCHIVED]},first:$first,after:$after){edges{node{id can{read}}} pageInfo{hasNextPage endCursor}}}`
	top, _ := query("visitor", roots, map[string]any{"first": 1})
	require.Empty(t, top.codes)
	require.Len(t, top.ids, 1)
	kept, _ := query("visitor", roots, map[string]any{"first": 1, "after": *top.cursor})
	require.Empty(t, kept.codes, "the cursor continues while its row is listed")
	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`, top.ids[0])
	require.NoError(t, err)
	revoked, _ := query("visitor", roots, map[string]any{"first": 1, "after": *top.cursor})
	require.Equal(t, []string{"VALIDATION"}, revoked.codes, "a revoked cursor row")
}

// A spaces list whose bounded chunks (first+1, twice and four times that) decide no listed row refuses the page with the
// visit budget rather than a short page: fifteen archived top-level spaces ordered first hide everything from the visitor
// in the top level's ACTIVE and ARCHIVED (rows 115/118 need an active, demo or inactive root). The witness moved off the
// subspaces, where a private child keeps its face card wherever its parent is read.
func TestSpacesVisitBudgetOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var hidden []uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT array_agg(create_space_graph(platform_id(),'dialog-'||gen_random_uuid(),'Hidden '||n,
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT account_id FROM space WHERE id=$1),$2)) FROM generate_series(1,15) n`, f.privateTop, f.owner).Scan(&hidden))
	_, err = tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=ANY($1) AND fact_id='visibility'`, hidden)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE entity SET created_at=(SELECT min(created_at)-interval '1 day' FROM entity) WHERE id=ANY($1)`, hidden)
	require.NoError(t, err)
	var active []uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT array_agg(e.id ORDER BY e.created_at,e.id) FROM entity e JOIN entity_fact f
 ON f.entity_id=e.id AND f.fact_id='visibility' WHERE e.parent_id=platform_id() AND e.id<>e.parent_id AND e.entity_type='space'
 AND e.authoring_scope_id IS NULL AND (f.value).string_value='active'`).Scan(&active))
	require.NoError(t, tx.Commit(ctx))
	for first, code := range map[int]string{1: "VISIT_BUDGET_EXHAUSTED", 20: ""} {
		var result struct {
			Data *struct {
				Spaces *struct {
					Edges []struct{ Node struct{ ID uuid.UUID } }
				}
			}
			Errors []struct {
				Extensions struct{ Code string }
			}
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors["visitor"])))
		}))
		body, err := json.Marshal(map[string]any{"query": `query($first:Int!){spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE,ARCHIVED]},first:$first){edges{node{id}}}}`,
			"variables": map[string]any{"first": first}})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		require.NoError(t, response.Body.Close())
		server.Close()
		if code == "" {
			require.Empty(t, result.Errors, "first 20 decides 21 then 42 candidates and lists the active roots")
			listed := make([]uuid.UUID, 0, len(result.Data.Spaces.Edges))
			for _, edge := range result.Data.Spaces.Edges {
				listed = append(listed, edge.Node.ID)
			}
			require.Equal(t, active, listed)
			continue
		}
		require.Len(t, result.Errors, 1)
		require.Equal(t, code, result.Errors[0].Extensions.Code, "fourteen candidates decided, none listed, more left")
	}
}

// A Space reference (a parent, resolve's ancestors and closestReadable) answers what its own projection fills, equal to
// the space's own node and covering the client's NativeSpaceAbout parent selection, can included; its leads, member count
// and membership are page-only and answer null, never empty.
func TestSpaceReferencesServeTheirOwnValuesOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	card := `id entityType handle url kind status createdAt tags depth isContentPublic pinned sortOrder settings about{displayName}`
	for actor, context := range f.actors {
		post := func(query string) (data map[string]any, codes []string) {
			var result struct {
				Data   map[string]any
				Errors []struct{ Extensions struct{ Code string } }
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), context)))
			}))
			defer server.Close()
			body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"parent": f.imported, "child": f.pinnedFirst,
				"url": "/imported-" + f.imported.String()}})
			require.NoError(t, err)
			response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			for _, e := range result.Errors {
				codes = append(codes, e.Extensions.Code)
			}
			return result.Data, codes
		}
		data, codes := post(`query($parent:UUID!,$child:UUID!){direct:node(id:$parent){... on Space{` + card + `}}
 child:node(id:$child){... on Space{parent{` + card + `}}}}`)
		require.Empty(t, codes, actor)
		require.NotNil(t, data["direct"], actor)
		require.Equal(t, data["direct"], data["child"].(map[string]any)["parent"], actor)
		// a lead's About is built on its name even when only another About field is selected
		data, codes = post(`query($parent:UUID!){node(id:$parent){... on Space{leads{id about{tagline}}}}}`)
		require.Empty(t, codes, actor)
		require.Equal(t, []any{map[string]any{"id": f.lead.String(), "about": map[string]any{"tagline": nil}}}, data["node"].(map[string]any)["leads"], actor)
		// one root's Space About and its leads' About project apart: different avatar leaves on each answer as each alone
		space, codes := post(`query($parent:UUID!){node(id:$parent){... on Space{id about{facets { namespace name value }}}}}`)
		require.Empty(t, codes, actor)
		lead, codes := post(`query($parent:UUID!){node(id:$parent){... on Space{leads{id about{facets { namespace name value }}}}}}`)
		require.Empty(t, codes, actor)
		both, codes := post(`query($parent:UUID!){node(id:$parent){... on Space{id about{facets { namespace name value }} leads{id about{facets { namespace name value }}}}}}`)
		require.Empty(t, codes, "%s: the Space and its lead use separate projections", actor)
		require.Equal(t, space["node"].(map[string]any)["about"], both["node"].(map[string]any)["about"], actor)
		require.Equal(t, lead["node"].(map[string]any)["leads"], both["node"].(map[string]any)["leads"], actor)
		// a reference row answers only what its arm reads: its page-only fields are null, never a manufactured empty
		for field, query := range map[string]string{
			"leads":       `query($child:UUID!){node(id:$child){... on Space{parent{leads{id}}}}}`,
			"memberCount": `query($child:UUID!){node(id:$child){... on Space{parent{memberCount}}}}`,
			"membership":  `query($child:UUID!){node(id:$child){... on Space{parent{membership{roles}}}}}`,
		} {
			data, codes := post(query)
			require.Empty(t, codes, "%s: %s", actor, query)
			parent := data["node"].(map[string]any)["parent"].(map[string]any)
			require.Contains(t, parent, field)
			require.Nil(t, parent[field], "%s: %s", actor, query)
		}
		// a reference row's can is its own declared read_can_rules, equal to the space's own node
		data, codes = post(`query($parent:UUID!,$child:UUID!){direct:node(id:$parent){... on Space{can{read update join apply}}}
 child:node(id:$child){... on Space{parent{can{read update join apply}}}}}`)
		require.Empty(t, codes, "%s: a reference's can", actor)
		require.NotNil(t, data["direct"].(map[string]any)["can"], actor)
		require.Equal(t, data["direct"].(map[string]any)["can"], data["child"].(map[string]any)["parent"].(map[string]any)["can"], actor)
	}
}

// Space.settings by each space's own tier on parents and resolve ancestors.
func TestSpaceSettingsOnReferencesOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	pool, handler, imported, pinnedFirst, actors := f.pool, f.handler, f.imported, f.pinnedFirst, f.actors
	stored := func(id uuid.UUID) map[string]any { return f.stored(t, id) }
	// Space.settings answers by each space's own tier wherever a Space is admitted, a parent or a resolve ancestor too,
	// so a readable parent's settings match its own node.
	for name, query := range map[string]string{
		"parent":   `query($id:UUID!){node(id:$id){... on Space{parent{id settings}}}}`,
		"ancestor": `query($id:UUID!){node(id:$id){id}}`,
	} {
		var result struct {
			Data   map[string]map[string]any
			Errors []json.RawMessage
		}
		variables := map[string]any{"id": pinnedFirst}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actors["member"])))
		}))
		if name == "ancestor" {
			var handle string
			require.NoError(t, pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, pinnedFirst).Scan(&handle))
			query, variables = `query($url:String!){resolve(url:$url){ancestors{... on Space{settings}}}}`, map[string]any{"url": "/imported-" + imported.String() + "/challenges/" + handle}
		}
		body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		require.NoError(t, response.Body.Close())
		server.Close()
		require.Empty(t, result.Errors, name)
		settings := any(nil)
		if name == "parent" {
			settings = result.Data["node"]["parent"].(map[string]any)["settings"]
		} else {
			settings = result.Data["resolve"]["ancestors"].([]any)[0].(map[string]any)["settings"]
		}
		require.Equal(t, stored(imported), settings, name)
	}
}

// Post cards and node(id) answer the declared can flags, including comment through the post's room.
// The selected privileges agree with the evaluator, and the post's space and a subspace's parent use their own read.
func TestPostCardsAndParentsAnswerTheirCanOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	// an open root, so a registered non-member may join it (grant rows 104/107) and join is decided both ways
	_, err := f.owner.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'space','membership_policy',
 ROW('string',NULL,NULL,'open')::authz_scalar) ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.targets["L0 space"])
	require.NoError(t, err)
	// the public root's post has its comments room, so comment is decided by CREATE_MESSAGE on it
	_, err = f.owner.Exec(t.Context(), `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$1),'comments')`, f.targets["L0 post"])
	require.NoError(t, err)
	type card struct {
		ID         uuid.UUID
		EntityType string
		Can        *struct {
			Read, Update, Delete, Respond, Move, MoveTask, ManageColumns, Comment, Join, Apply bool
			Privileges                                                                         []string
		}
		Parent *struct {
			ID  uuid.UUID
			Can *struct{ Join, Apply bool }
		}
	}
	read := func(t *testing.T, actor app.ActorContext, query string, variables map[string]any) (codes []string, data json.RawMessage) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
		}))
		defer server.Close()
		body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		var result struct {
			Data   json.RawMessage
			Errors []struct{ Extensions struct{ Code string } }
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return codes, result.Data
	}
	expect := func(t *testing.T, actor app.ActorContext, post card) {
		t.Helper()
		require.NotNil(t, post.Can, post.ID)
		require.Equal(t, f.answered(t, actor, post.ID, "READ"), post.Can.Read, post.ID)
		require.Contains(t, post.Can.Privileges, "READ", post.ID)
		require.Equal(t, f.answered(t, actor, post.ID, "FILE_UPLOAD"), slices.Contains(post.Can.Privileges, "FILE_UPLOAD"), post.ID)
		// each flag by the privilege its declared read_can_rules row names (self operands)
		for privilege, flag := range map[app.AuthorizationPrivilege]map[string]bool{
			"UPDATE": {"update": post.Can.Update, "manageColumns": post.Can.ManageColumns}, "DELETE": {"delete": post.Can.Delete},
			"CONTRIBUTE": {"respond": post.Can.Respond}, "MOVE": {"move": post.Can.Move}, "MOVE_TASK": {"moveTask": post.Can.MoveTask},
		} {
			allowed := f.answered(t, actor, post.ID, privilege)
			require.Equal(t, allowed, slices.Contains(post.Can.Privileges, string(privilege)), "%s %s", post.ID, privilege)
			for name, value := range flag {
				require.Equal(t, allowed, value, "%s %s", post.ID, name)
			}
		}
		var room *uuid.UUID
		require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT (SELECT t.id FROM entity te JOIN room t ON t.id=te.id AND t.kind='comments'
 WHERE te.parent_id=$1 ORDER BY t.id LIMIT 1)`, post.ID).Scan(&room))
		require.Equal(t, room != nil && f.answered(t, actor, *room, "CREATE_MESSAGE"), post.Can.Comment, post.ID)
	}
	// the client's tree read names its row types (rooms in the tree are not served: no bootNode case)
	const cards = `query($root:UUID!){subtree(root:$root,maxDepth:3,includeRoot:true,types:["space","post"],first:20){edges{node{id entityType
 ... on Post{can{read update delete respond move moveTask manageColumns comment privileges}}}}}}`
	const node = `query($id:UUID!){node(id:$id){id entityType ... on Post{can{read update delete respond move moveTask manageColumns comment privileges}}}}`
	const parent = `query($id:UUID!){node(id:$id){id ... on Space{parent{id can{join apply}}}}}`
	seen := map[string]map[bool]bool{"update": {}, "comment": {}, "join": {}}
	for _, name := range readRulesActors {
		t.Run(name, func(t *testing.T) {
			actor := f.actors[name]
			codes, data := read(t, actor, cards, map[string]any{"root": f.targets["L0 space"]})
			require.Empty(t, codes)
			var tree struct {
				Subtree *struct{ Edges []struct{ Node card } }
			}
			require.NoError(t, json.Unmarshal(data, &tree))
			require.NotNil(t, tree.Subtree, "the tree is never nulled")
			posts := 0
			for _, edge := range tree.Subtree.Edges {
				if edge.Node.EntityType == "post" {
					posts++
					expect(t, actor, edge.Node)
					seen["update"][edge.Node.Can.Update], seen["comment"][edge.Node.Can.Comment] = true, true
				}
			}
			require.Positive(t, posts)

			codes, data = read(t, actor, node, map[string]any{"id": f.targets["L0 post"]})
			require.Empty(t, codes)
			var single struct{ Node *card }
			require.NoError(t, json.Unmarshal(data, &single))
			require.NotNil(t, single.Node)
			expect(t, actor, *single.Node)

			codes, data = read(t, actor, parent, map[string]any{"id": f.targets["L1 space"]})
			require.Empty(t, codes)
			var sub struct{ Node *card }
			require.NoError(t, json.Unmarshal(data, &sub))
			require.NotNil(t, sub.Node)
			require.NotNil(t, sub.Node.Parent)
			require.Equal(t, f.targets["L0 space"], sub.Node.Parent.ID)
			require.NotNil(t, sub.Node.Parent.Can)
			// the flags are the verdicts for a viewer with no standing; a member is offered neither action (server-go#285)
			var member bool
			require.NoError(t, f.runtime.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2
 AND role::text='member' AND (expires_at IS NULL OR expires_at>now()))`, actor.Effective, f.targets["L0 space"]).Scan(&member))
			require.Equal(t, f.answered(t, actor, f.targets["L0 space"], "JOIN") && !member, sub.Node.Parent.Can.Join)
			require.Equal(t, f.answered(t, actor, f.targets["L0 space"], "APPLY") && !member, sub.Node.Parent.Can.Apply)
			seen["join"][sub.Node.Parent.Can.Join] = true

			codes, data = read(t, actor, `query($id:UUID!){node(id:$id){id ... on Post{space{id}}}}`, map[string]any{"id": f.targets["L1 post"]})
			require.Empty(t, codes)
			var placement struct {
				Node struct{ Space *struct{ ID uuid.UUID } }
			}
			require.NoError(t, json.Unmarshal(data, &placement))
			require.NotNil(t, placement.Node.Space)
			require.Equal(t, f.targets["L1 space"], placement.Node.Space.ID)
		})
	}
	for flag, values := range seen {
		require.Equal(t, map[bool]bool{true: true, false: true}, values, "%s is both granted and refused across the actors", flag)
	}
}

// The can flags use the Form, or a task board framed as a form, and its nearest space, even before any responses exist.
// A board with any other framing takes none of the form rules, whatever reader fact it carries.
func TestEmptyFormCanFlagsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	ctx := t.Context()
	publicChild, optedInChild := f.targets["L1 space"], f.targets["opted-in L1 private space"]
	archivedChild := f.targets["L2 private under public L1 under archived top"]
	var platformSpace *uuid.UUID
	require.NoError(t, f.owner.QueryRow(ctx, "SELECT entity_space(platform_id())").Scan(&platformSpace))
	require.Nil(t, platformSpace)
	const document = `query($id: UUID!, $root: UUID!) {
	 node(id: $id) { ... on Post { id can { readAllResponses moderateResponses } } }
	 subtree(root: $root, maxDepth: 1, types: ["post"]) { edges { node { id ... on Post { can { readAllResponses moderateResponses } } } } }
	}`
	type answer struct {
		ID  uuid.UUID
		Can *struct{ ReadAllResponses, ModerateResponses bool }
	}
	read := func(t *testing.T, actor app.ActorContext, post, space uuid.UUID, readAll bool) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]uuid.UUID{"id": post, "root": space}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		var result struct {
			Errors []json.RawMessage
			Data   struct {
				Node    *answer
				Subtree struct{ Edges []struct{ Node answer } }
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors, response.Body.String())
		require.NotNil(t, result.Data.Node)
		point := result.Data.Node
		require.Equal(t, post, point.ID)
		require.NotNil(t, point.Can)
		require.Equal(t, readAll, f.answered(t, actor, post, "READ_RESPONSES"))
		require.Equal(t, readAll, point.Can.ReadAllResponses)
		require.Equal(t, f.answered(t, actor, space, "CREATE"), point.Can.ModerateResponses)
		index := slices.IndexFunc(result.Data.Subtree.Edges, func(edge struct{ Node answer }) bool { return edge.Node.ID == post })
		require.NotEqual(t, -1, index, "the Form is present in the subtree")
		require.Equal(t, *point, result.Data.Subtree.Edges[index].Node)
	}
	// Platform content access keeps a board under an archived root readable; an admin role there opens no answers. Under
	// an archived root that opted in to support, the member and support cannot read the board, so the evaluator answers.
	member, support := f.actors["member"], f.actors["support"]
	var archivedTop uuid.UUID
	require.NoError(t, f.owner.QueryRow(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
	 WHERE fact_id='allow_platform_support_as_admin' AND entity_id=(SELECT a.id FROM entity_ancestors($1) a
	 WHERE a.entity_type='space' ORDER BY a.depth DESC LIMIT 1) RETURNING entity_id`, archivedChild).Scan(&archivedTop))
	_, err := f.owner.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin'),($3,$4,'member')",
		f.actors["platform"].Effective, archivedChild, member.Effective, archivedTop)
	require.NoError(t, err)
	type adminOnlyForm struct {
		id     uuid.UUID
		framed bool
	}
	boards := []struct {
		name, kind, framing string
		framed              bool
	}{{"form", "form", "", true}, {"form-framed board", "task_board", "form", true}, {"text-framed board takes no form rules", "task_board", "text", false}}
	adminOnlyForms := make([]adminOnlyForm, 0, len(boards))
	for _, board := range boards {
		form := func(parent uuid.UUID, audience string) (id uuid.UUID) {
			require.NoError(t, f.owner.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types)
			 VALUES(create_entity_with_profile('post',$1,NULL,'Empty form',p_created_by=>$2),$3,'{}'::text[]) RETURNING id`,
				parent, f.actors["admin"].Effective, board.kind).Scan(&id))
			// An empty audience keeps each answer to its author: no response_readers fact. A board's framing is its fact.
			_, err := f.owner.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
			 SELECT $1,'post',fact::authz_fact_name,ROW('string',NULL,NULL,value)::authz_scalar
			 FROM (VALUES ('draft_filter','published'),('response_readers',$2),('board_framing',$3)) facts(fact,value) WHERE value<>''
			 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, id, audience, board.framing)
			require.NoError(t, err)
			return id
		}
		adminOnly, members := form(publicChild, "admin"), form(publicChild, "member")
		optedInForm, supportOwn := form(optedInChild, "admin"), form(optedInChild, "")
		archived, own := form(archivedChild, "admin"), form(publicChild, "")
		adminOnlyForms = append(adminOnlyForms, adminOnlyForm{adminOnly, board.framed})
		require.False(t, f.answered(t, member, form(archivedTop, "member"), "READ_RESPONSES"), "%s: archived, members", board.name)
		require.False(t, f.answered(t, support, archived, "READ_RESPONSES"), "%s: archived, opted-in support", board.name)
		// An answer's author withdraws it only where the form rules apply.
		var reply uuid.UUID
		require.NoError(t, f.owner.QueryRow(ctx, `INSERT INTO post(id,content_kind)
		 VALUES(create_entity_with_profile('post',$1,NULL,'Answer',p_created_by=>$2),'form_response') RETURNING id`,
			members, member.Effective).Scan(&reply))
		require.Equal(t, board.framed, f.answered(t, member, reply, "DELETE"), "%s: withdraw own answer", board.name)
		for _, tc := range []struct {
			name, actor string
			post, space uuid.UUID
			want        bool
		}{
			{"admin can read an empty admin-only Form", "admin", adminOnly, publicChild, true},
			{"admin cannot read answers kept to their authors", "admin", own, publicChild, false},
			{"member cannot read an admin-only Form", "member", adminOnly, publicChild, false},
			{"member can read an empty member Form", "member", members, publicChild, true},
			{"non-member cannot read a member Form", "non-member", members, publicChild, false},
			{"visitor cannot read a member Form", "visitor", members, publicChild, false},
			{"support needs opt-in", "support", adminOnly, publicChild, false},
			{"opted-in support can read an empty Form", "support", optedInForm, optedInChild, true},
			{"opted-in support cannot read answers kept to their authors", "support", supportOwn, optedInChild, false},
			{"an archived root closes the Form to its admin", "platform", archived, archivedChild, false},
		} {
			t.Run(board.name+"/"+tc.name, func(t *testing.T) { read(t, f.actors[tc.actor], tc.post, tc.space, tc.want && board.framed) })
		}
	}

	_, err = f.owner.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')", member.Effective, publicChild)
	require.NoError(t, err)
	require.False(t, f.answered(t, member, f.targets["L0 space"], "CREATE"))
	require.True(t, f.answered(t, member, publicChild, "CREATE"))
	for _, adminOnly := range adminOnlyForms {
		read(t, member, adminOnly.id, publicChild, adminOnly.framed)
	}
}

// Space.subspaces lists the direct child spaces in legacy's order (subspace.ordering.ts:19-36): pinned first, then
// sort order, then the name ignoring case; first cuts the list, and a nested subspaces reads one more level (#142).
func TestSpaceSubspacesFieldOverHTTPAsRuntime(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	var grandchild uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Grandchild','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$3)`,
		f.pinnedFirst, "dialog-"+uuid.NewString(), f.member).Scan(&grandchild))
	const document = `query($root: UUID!, $first: Int) { node(id: $root) { id ... on Space {
	 subspaces(first: $first) { id about { displayName } subspaces { id } } } } }`
	type child struct {
		ID        uuid.UUID
		About     struct{ DisplayName string }
		Subspaces []struct{ ID uuid.UUID }
	}
	read := func(actor string, root uuid.UUID, first int) (children []child, statements int64) {
		t.Helper()
		var result struct {
			Data   struct{ Node *struct{ Subspaces []child } }
			Errors []json.RawMessage
		}
		before := f.trace.reads.Load()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actors[actor])))
		}))
		defer server.Close()
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"root": root, "first": first}})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data.Node)
		return result.Data.Node.Subspaces, f.trace.reads.Load() - before
	}
	children, statements := read("member", f.imported, 60)
	ids := make([]uuid.UUID, len(children))
	for i, c := range children {
		ids[i] = c.ID
	}
	require.Equal(t, []uuid.UUID{f.pinnedFirst, f.pinnedSecond, f.tieSecond, f.tieFirst, f.unpinnedLowOrder, f.unpinnedAlpha}, ids)
	require.Equal(t, "Delta", children[0].About.DisplayName)
	require.Equal(t, []struct{ ID uuid.UUID }{{grandchild}}, children[0].Subspaces)
	require.Empty(t, children[1].Subspaces)
	require.EqualValues(t, 3, statements, "the node page, then one read of the children's faces per subspaces level")
	first, _ := read("visitor", f.imported, 2)
	require.Len(t, first, 2)
	require.Equal(t, f.pinnedFirst, first[0].ID)
	require.Equal(t, f.pinnedSecond, first[1].ID)
	none, _ := read("member", f.unpinnedAlpha, 60)
	require.Empty(t, none)
}
