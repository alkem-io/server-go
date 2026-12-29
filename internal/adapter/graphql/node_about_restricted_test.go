package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gql "github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Exact merged b95 NativeSpaceAbout operation, including parent and both visuals.
const candidateNodeAboutQuery = `query NativeSpaceAbout($id: UUID!) {
  node(id: $id) {
    id
    entityType
    ... on Space {
      url
      depth
      parent { id url about { displayName } }
      about {
        displayName
        tagline
        description
        facets { namespace name value }
      }
    }
  }
}
`

type nodeAboutTrace struct {
	postgres.SQLTracer
	reads      atomic.Int64
	keyed      atomic.Int64
	viewer     atomic.Int64
	navigation atomic.Int64
	page       atomic.Pointer[pgx.TraceQueryStartData]
	oldReads   atomic.Int64
	cause      atomic.Pointer[pgconn.PgError]
}

func (trace *nodeAboutTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace.count(data.SQL, data.Args)
	return trace.SQLTracer.TraceQueryStart(ctx, conn, data)
}
func (trace *nodeAboutTrace) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	trace.count(data.SQL, data.Args)
	trace.recordError(data.Err)
	trace.SQLTracer.TraceBatchQuery(ctx, conn, data)
}
func (trace *nodeAboutTrace) count(sql string, args []any) {
	switch pgscope.StatementName(sql) {
	case "ReadSubtreePage", "ReadKeyedFaces", "ReadCardFaces":
		trace.page.Store(&pgx.TraceQueryStartData{SQL: sql, Args: args})
		trace.reads.Add(1)
	case "ReadRouteResolution":
		trace.reads.Add(1)
		trace.keyed.Add(1)
	case "ReadViewerFace":
		trace.reads.Add(1)
		trace.viewer.Add(1)
	case "ReadSpaceNavigation":
		trace.page.Store(&pgx.TraceQueryStartData{SQL: sql, Args: args})
		trace.reads.Add(1)
		trace.navigation.Add(1)
	case "ReadLastVisibleActivity": // Space.lastActivityAt, read beside the page only when selected
		trace.reads.Add(1)
	case "ResolveBootPath":
		trace.oldReads.Add(1)
	}
}
func (trace *nodeAboutTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	trace.recordError(data.Err)
	trace.SQLTracer.TraceQueryEnd(ctx, conn, data)
}
func (trace *nodeAboutTrace) recordError(err error) {
	var cause *pgconn.PgError
	if errors.As(err, &cause) {
		trace.cause.Store(cause)
	}
}

type nodeAboutFixture struct {
	owner             *pgxpool.Pool
	runtime           *pgxpool.Pool
	store             *postgres.Store
	trace             *nodeAboutTrace
	handler           http.Handler
	actor             app.ActorContext
	root              uuid.UUID
	rootHandle        string
	privateRoot       uuid.UUID
	descriptionAnswer atomic.Int32
}

func newNodeAboutFixture(t *testing.T, privateDescription bool) *nodeAboutFixture {
	t.Helper()
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var actor, account uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Node','Owner','Node owner') g) user_graph`, uuid.NewString()+"@example.test").Scan(&actor, &account))
	f := &nodeAboutFixture{owner: owner, actor: app.ActorContext{Requester: actor, Effective: actor}, rootHandle: "node-root-" + uuid.NewString(), trace: &nodeAboutTrace{}}
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Actual public root',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`, f.rootHandle, account, actor).Scan(&f.root))
	_, err = tx.Exec(ctx, `UPDATE profile SET tagline='',description='Actual persisted description' WHERE entity_id=ANY($1::uuid[])`, []uuid.UUID{f.root})
	require.NoError(t, err)
	if privateDescription {
		_, err = tx.Exec(ctx, `UPDATE entity_type_config SET read_field_privileges=ARRAY(
   SELECT ROW(f.field,f.privilege)::authz_read_field_privilege FROM (
    SELECT field,privilege FROM unnest(read_field_privileges) WHERE field<>'description'
    UNION ALL SELECT 'description'::authz_read_field,'READ'::authz_privilege
   ) f ORDER BY f.field::text) WHERE entity_type='space'`)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Actual private root',
   '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`,
			"node-private-"+uuid.NewString(), account, actor).Scan(&f.privateRoot))
		_, err = tx.Exec(ctx, `UPDATE profile SET tagline='',description=$2 WHERE entity_id=$1`, f.privateRoot, "Actual private description")
		require.NoError(t, err)
		var stored string
		require.NoError(t, tx.QueryRow(ctx, `SELECT description FROM profile WHERE entity_id=$1`, f.privateRoot).Scan(&stored))
		require.Equal(t, "Actual private description", stored, "the denied value really exists before any HTTP read")
	}

	require.NoError(t, tx.Commit(ctx))
	// One database role, like legacy: the server runs on the owner's connection.
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = f.trace
	f.runtime, err = pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(f.runtime.Close)
	testkit.RequireSchema(t, ctx, f.runtime)
	f.trace.cause.Store(nil)
	store := registeredStore(t, pgscope.New(f.runtime))
	f.store = store
	reader := &app.SubtreeService{Repository: nodeAboutReadRepository{Store: store, descriptionAnswer: &f.descriptionAnswer}, Faces: store}
	services := &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()}), true, false, store.WithQueryRead)
	return f
}

type nodeAboutReadRepository struct {
	*postgres.Store
	descriptionAnswer *atomic.Int32
}

func TestQueryRootSQLFailureDoesNotAbortSibling(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	source := pgscope.New(f.runtime)
	reader := &app.SubtreeService{Repository: f.store, Faces: f.store}
	services := &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: f.store}}
	es := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()})
	failed := make(chan struct{})
	handler := graphadapter.NewServer(es, true, false, func(ctx context.Context, read func(context.Context) error) error {
		return f.store.WithQueryRead(ctx, func(ctx context.Context) error {
			root := gql.GetRootFieldContext(ctx)
			if root == nil {
				return read(ctx)
			}
			if root.Field.Alias == "failed" {
				defer close(failed)
				return source.Read(ctx, time.Second, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
					return view.QueryRow(ctx, "SELECT 1 / 0").Scan(new(int))
				})
			}
			select {
			case <-failed:
				return read(ctx)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	})
	body, err := json.Marshal(map[string]any{
		"query":     `query($id:UUID!){failed:node(id:$id){id} sibling:node(id:$id){id}}`,
		"variables": map[string]any{"id": f.root},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), f.actor), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var response struct {
		Data struct {
			Failed  *struct{ ID uuid.UUID }
			Sibling *struct{ ID uuid.UUID }
		}
		Errors []struct{ Path []string }
	}
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Len(t, response.Errors, 1)
	require.Equal(t, []string{"failed"}, response.Errors[0].Path)
	require.Nil(t, response.Data.Failed)
	require.NotNil(t, response.Data.Sibling)
	require.Equal(t, f.root, response.Data.Sibling.ID)
}

func (r nodeAboutReadRepository) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	batch, err := r.Store.ReadSubtreePage(ctx, query, after, order, first)
	if batch != nil {
		if root := batch.Headers[query.Root]; root != nil {
			if allowed, answered := root.Details.ReadFieldVerdicts["description"]; answered {
				value := int32(0)
				if allowed {
					value = 1
				}
				r.descriptionAnswer.Store(value)
			}
		}
	}
	return batch, err
}

type nodeAboutResponse struct {
	Data *struct {
		Node *struct {
			ID     uuid.UUID `json:"id"`
			URL    *string   `json:"url"`
			Depth  int       `json:"depth"`
			Parent *struct {
				ID    uuid.UUID `json:"id"`
				URL   *string   `json:"url"`
				About struct {
					DisplayName string `json:"displayName"`
				}
			} `json:"parent"`
			About *struct {
				DisplayName string  `json:"displayName"`
				Tagline     *string `json:"tagline"`
				Description *string `json:"description"`
				Facets      metaResponseFacets
			} `json:"about"`
		} `json:"node"`
	} `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

// post sends one GraphQL request as actor over HTTP and decodes its answer into result.
func (f *nodeAboutFixture) post(t *testing.T, actor app.ActorContext, query string, variables map[string]any, result any) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
	}))
	t.Cleanup(server.Close)
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, json.NewDecoder(response.Body).Decode(result))
}

func (f *nodeAboutFixture) request(t *testing.T, actor app.ActorContext, id uuid.UUID) nodeAboutResponse {
	t.Helper()
	f.trace.cause.Store(nil)
	f.descriptionAnswer.Store(-1)
	before := f.trace.reads.Load()
	var result nodeAboutResponse
	f.post(t, actor, candidateNodeAboutQuery, map[string]any{"id": id}, &result)
	if cause := f.trace.cause.Load(); cause != nil {
		t.Logf("actual restricted Node SQL failure state=%s schema=%s table=%s column=%s message=%s where=%s", cause.Code, cause.SchemaName, cause.TableName, cause.ColumnName, cause.Message, cause.Where)
	}
	require.Equal(t, int64(1), f.trace.reads.Load()-before, "one shared read statement per Node point call")
	require.Zero(t, f.trace.oldReads.Load(), "point read must not execute legacy route lookup")
	return result
}
func TestNodeAboutRestrictedRuntimePublicData(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	for _, role := range []struct {
		name  string
		actor app.ActorContext
	}{
		{"anonymous", app.ActorContext{Anonymous: true}}, {"creator", f.actor},
	} {
		t.Run(role.name, func(t *testing.T) {
			result := f.request(t, role.actor, f.root)
			require.Empty(t, result.Errors, "legitimate About must return actual data")
			require.NotNil(t, result.Data)
			require.NotNil(t, result.Data.Node)
			node := result.Data.Node
			require.Equal(t, f.root, node.ID)
			require.Zero(t, node.Depth)
			expectedURL := "/" + f.rootHandle
			require.Equal(t, &expectedURL, node.URL)
			require.Nil(t, node.Parent)
			require.NotNil(t, node.About)
			require.Equal(t, "Actual public root", node.About.DisplayName)
			require.NotNil(t, node.About.Tagline)
			require.NotNil(t, node.About.Description)
			require.Equal(t, "", *node.About.Tagline)
			require.Equal(t, "Actual persisted description", *node.About.Description)
			require.Nil(t, node.About.Facets.image("avatar"))
			require.Nil(t, node.About.Facets.image("banner"))
		})
	}

	t.Run("unknown", func(t *testing.T) {
		result := f.request(t, app.ActorContext{Anonymous: true}, uuid.New())
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data)
		require.Nil(t, result.Data.Node)
	})
}

func TestNodeAboutRestrictedRuntimePrivateDescriptionMask(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	for _, test := range []struct {
		name        string
		actor       app.ActorContext
		id          uuid.UUID
		description *string
	}{
		{"public anonymous", app.ActorContext{Anonymous: true}, f.root, new("Actual persisted description")},
		{"public creator", f.actor, f.root, new("Actual persisted description")},
		{"private anonymous", app.ActorContext{Anonymous: true}, f.privateRoot, nil},
		{"private creator", f.actor, f.privateRoot, new("Actual private description")},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := f.request(t, test.actor, test.id)
			require.Empty(t, result.Errors, "a real denied field must preserve the permitted node face")
			require.Nil(t, f.trace.cause.Load(), "the field mask must not be a driver or native-input error")
			require.NotNil(t, result.Data)
			require.NotNil(t, result.Data.Node)
			node := result.Data.Node
			require.Equal(t, test.id, node.ID)
			require.NotNil(t, node.About)
			require.NotEmpty(t, node.About.DisplayName)
			require.Equal(t, test.description, node.About.Description)
			expected := int32(0)
			if test.description != nil {
				expected = 1
			}
			require.Equal(t, expected, f.descriptionAnswer.Load(), "the same native read must supply the final field verdict")
		})
	}
}

func TestSubtreeRestrictedRuntimePopulatedDepthOne(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	tx, err := f.owner.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	children := []uuid.UUID{uuid.New(), uuid.New()}
	for i := range children {
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,$3,
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',
 NULL,$4)`, f.root,
			"child-"+children[i].String(), "Actual stored child", f.actor.Requester).Scan(&children[i]))
	}
	require.NoError(t, tx.Commit(t.Context()))
	slices.SortFunc(children, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	query := `query($root:UUID!,$after:String){subtree(root:$root,maxDepth:1,includeRoot:false,first:1,after:$after){
 pageInfo{hasNextPage endCursor} edges{cursor node{id ... on Space{about{displayName}}}}
 }}`
	for _, actor := range []app.ActorContext{{Anonymous: true}, f.actor} {
		var after *string
		actual := make([]uuid.UUID, 0, 2)
		for page := range 2 {
			before := f.trace.reads.Load()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
			}))
			t.Cleanup(server.Close)
			body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": f.root, "after": after}})
			require.NoError(t, err)
			response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
			require.NoError(t, err)
			var result struct {
				Errors []any `json:"errors"`
				Data   struct {
					Subtree struct {
						Edges []struct {
							Node struct{ ID uuid.UUID } `json:"node"`
						} `json:"edges"`
						PageInfo struct {
							HasNext bool    `json:"hasNextPage"`
							After   *string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"subtree"`
				} `json:"data"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			require.NoError(t, response.Body.Close())
			if cause := f.trace.cause.Load(); cause != nil {
				t.Logf("populated depth1 SQLSTATE %s: %s", cause.Code, cause.Message)
			}
			require.Empty(t, result.Errors, "populated depth1 must return real children")
			require.Equal(t, int64(1), f.trace.reads.Load()-before)
			require.Len(t, result.Data.Subtree.Edges, 1)
			actual = append(actual, result.Data.Subtree.Edges[0].Node.ID)
			require.Equal(t, page == 0, result.Data.Subtree.PageInfo.HasNext)
			after = result.Data.Subtree.PageInfo.After
			require.NotNil(t, after)
		}
		require.Equal(t, children, actual, "each actual direct child appears once in server ID order")
	}
}

// write runs one fenced write transaction on the fixture's database.
func (f *nodeAboutFixture) write(t *testing.T, write func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	write(ctx, tx)
	require.NoError(t, tx.Commit(ctx))
}

// space creates a space created by the fixture's actor: under parent, or top level in the root's account when parent is nil.
func (f *nodeAboutFixture) addSpace(t *testing.T, ctx context.Context, tx pgx.Tx, parent, id *uuid.UUID, policy string) (created uuid.UUID) {
	t.Helper()
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(COALESCE($1,platform_id()),$2,'Actual stored child',jsonb_strip_nulls(
 jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,'subspace_invites',false,
 'parent_rights_policy',$3::text,'allow_platform_support_as_admin',false,'visibility',CASE WHEN $1::uuid IS NULL THEN 'active' END)),
 (SELECT account_id FROM space WHERE id=$4 AND $1::uuid IS NULL),$5,$6)`, parent, "child-"+uuid.NewString(), policy, f.root,
		f.actor.Requester, id).Scan(&created))
	return created
}

// post creates a post under parent by the fixture's actor; a draft is read by its author only.
func (f *nodeAboutFixture) addPost(t *testing.T, ctx context.Context, tx pgx.Tx, parent uuid.UUID, id *uuid.UUID, status string) (created uuid.UUID) {
	t.Helper()
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types) VALUES(
 create_entity_with_profile('post',$1,NULL,'Actual stored post',NULL,NULL,$2,NULL,$3),'text',ARRAY['post']) RETURNING id`,
		parent, f.actor.Requester, id).Scan(&created))
	_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`,
		created, status)
	require.NoError(t, err)
	return created
}

type subtreeResponse struct {
	Data *struct {
		Subtree *struct {
			Edges []struct {
				Node struct{ ID uuid.UUID } `json:"node"`
			} `json:"edges"`
			PageInfo struct {
				HasNext bool    `json:"hasNextPage"`
				After   *string `json:"endCursor"`
			} `json:"pageInfo"`
		} `json:"subtree"`
	} `json:"data"`
	Errors []struct {
		Extensions struct{ Code string } `json:"extensions"`
	} `json:"errors"`
	Extensions struct {
		SQL int `json:"sqlQueries"`
	} `json:"extensions"`
}

const subtreeWitnessQuery = `query($root:UUID!,$depth:Int!,$include:Boolean,$kinds:[String!],$first:Int,$after:String){subtree(root:$root,
 maxDepth:$depth,includeRoot:$include,kinds:$kinds,first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}`

// subtree reads one page as actor over HTTP within the subtree SQL budget; variables default to depth 1, first 1.
func (f *nodeAboutFixture) subtree(t *testing.T, actor app.ActorContext, variables map[string]any) (result subtreeResponse) {
	t.Helper()
	query := map[string]any{"root": f.root, "depth": 1, "first": 1}
	maps.Copy(query, variables)
	f.post(t, actor, subtreeWitnessQuery, query, &result)
	require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, subtreeWitnessQuery).MaxSQL)
	return result
}

func (r subtreeResponse) ids(t *testing.T) []uuid.UUID {
	t.Helper()
	require.Empty(t, r.Errors)
	ids := make([]uuid.UUID, 0, len(r.Data.Subtree.Edges))
	for _, edge := range r.Data.Subtree.Edges {
		ids = append(ids, edge.Node.ID)
	}
	return ids
}

func (r subtreeResponse) refused(t *testing.T) string {
	t.Helper()
	require.Len(t, r.Errors, 1)
	return r.Errors[0].Extensions.Code
}

func TestSpaceNavigationKeepsTheRankedCursor(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var ids []uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		ids = []uuid.UUID{f.addSpace(t, ctx, tx, &f.root, nil, "inherit"), f.addSpace(t, ctx, tx, &f.root, nil, "inherit")}
	})
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	const query = `query($root:UUID!,$after:String){subtree(root:$root,maxDepth:1,types:["space","room"],
 kinds:["updates"],kindTypes:["room"],first:1,after:$after){
 pageInfo{hasNextPage endCursor} edges{node{id ... on Space{about{displayName tagline}}}}}}`
	vars := map[string]any{"root": f.root}
	for i, id := range ids {
		var result subtreeResponse
		f.post(t, f.actor, query, vars, &result)
		require.Equal(t, []uuid.UUID{id}, result.ids(t))
		require.Equal(t, i == 0, result.Data.Subtree.PageInfo.HasNext)
		require.NotNil(t, result.Data.Subtree.PageInfo.After)
		vars["after"] = result.Data.Subtree.PageInfo.After
	}
	require.Equal(t, int64(2), f.trace.navigation.Load())
	delete(vars, "after")
	var result subtreeResponse
	f.post(t, f.actor, strings.Replace(query, "displayName tagline", "displayName tagline description", 1), vars, &result)
	require.Equal(t, ids[:1], result.ids(t))
	require.Equal(t, int64(2), f.trace.navigation.Load(), "an additional profile field uses the general statement")
}

func TestPlatformSpaceNavigationStopsAtTombstones(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var child, deleted uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		child = f.addSpace(t, ctx, tx, &f.root, nil, "inherit")
		deleted = f.addSpace(t, ctx, tx, nil, nil, "inherit")
	})
	ctx := app.WithActor(t.Context(), f.actor)
	require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		_, err := tx.SpaceWrites().RelocateDeletedSpace(ctx, deleted, []uuid.UUID{deleted}, f.actor.Effective)
		return err
	}))
	var parentType string
	require.NoError(t, f.owner.QueryRow(ctx, `SELECT p.entity_type FROM entity e JOIN entity p ON p.id=e.parent_id WHERE e.id=$1`, deleted).Scan(&parentType))
	require.Equal(t, "tombstones", parentType)

	const query = `query($root:UUID!,$after:String){subtree(root:$root,maxDepth:2,types:["space"],stopAt:["template"],first:1,after:$after){
 pageInfo{hasNextPage endCursor} edges{node{id %s}}}}`
	for _, shape := range []struct{ statement, fields string }{
		{"ReadSpaceNavigation", ""},
		{"ReadSubtreePage", "... on Space{about{description}}"},
	} {
		t.Run(shape.statement, func(t *testing.T) {
			vars := map[string]any{"root": entity.PlatformID}
			for i, id := range []uuid.UUID{f.root, child} {
				var result subtreeResponse
				f.post(t, f.actor, fmt.Sprintf(query, shape.fields), vars, &result)
				require.Equal(t, []uuid.UUID{id}, result.ids(t))
				require.Equal(t, i == 0, result.Data.Subtree.PageInfo.HasNext)
				require.NotNil(t, result.Data.Subtree.PageInfo.After)
				vars["after"] = result.Data.Subtree.PageInfo.After

				sent := f.trace.page.Load()
				require.NotNil(t, sent)
				require.Equal(t, shape.statement, pgscope.StatementName(sent.SQL))
				require.Contains(t, sent.Args, []string{"template", "tombstones"}, "the native walk stops at the deleted branch on both pages")
			}
		})
	}
	require.Equal(t, int64(2), f.trace.navigation.Load())
}

func TestSpaceChildHierarchyRunsOnlyWhenSelected(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var child uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		child = f.addSpace(t, ctx, tx, &f.root, nil, "inherit")
		_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
 WHERE entity_id=ANY($1::uuid[]) AND fact_id='allow_subspaces'`, []uuid.UUID{f.root, child})
		require.NoError(t, err)
	})
	ctx := t.Context()
	tx, err := f.owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, f.actor.Effective.String())
	require.NoError(t, err)
	for _, shape := range []struct {
		statement string
		id        uuid.UUID
		query     string
	}{
		{"ReadSubtreePage", f.root, `query($root:UUID!){node(id:$root){id ... on Space{depth can{read %s}}}}`},
		{"ReadSubtreePage", child, `query($root:UUID!){spaces(filter:{parent:$root,kind:SPACE}){edges{node{id depth can{read %s}}}}}`},
		{"ReadKeyedFaces", f.root, `query($url:String!){resolve(url:$url){node{id ... on Space{depth can{read %s}}}}}`},
	} {
		for _, field := range []string{"", "createSubspace"} {
			var result struct {
				Data   json.RawMessage
				Errors []json.RawMessage
			}
			f.post(t, f.actor, fmt.Sprintf(shape.query, field), map[string]any{"root": f.root, "url": "/" + f.rootHandle}, &result)
			require.Empty(t, result.Errors)
			require.Contains(t, string(result.Data), shape.id.String())
			want := 0
			if field != "" {
				want = 1
				require.Contains(t, string(result.Data), `"createSubspace":true`)
			} else {
				require.NotContains(t, string(result.Data), `"createSubspace"`)
			}

			sent := f.trace.page.Load()
			require.NotNil(t, sent)
			require.Equal(t, shape.statement, pgscope.StatementName(sent.SQL))
			rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+sent.SQL, sent.Args...)
			require.NoError(t, err)
			plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			scans := 0
			for _, line := range plan {
				if strings.Contains(line, "Scan") && strings.Contains(line, "entity_type_allowed_hierarchy") {
					t.Logf("%s (createSubspace selected: %t): %s", shape.statement, want == 1, strings.TrimSpace(line))
					if !strings.Contains(line, "never executed") {
						require.Regexp(t, `rows=1(\.0+)? loops=1\)`, line)
						scans++
					}
				}
			}
			require.Equal(t, want, scans, "%s lookup, createSubspace selected: %t", shape.statement, want == 1)
		}
	}
}

// A cursor is bound to its actor, request and order and names a listed row: once the viewer may no longer see that
// row it is refused, never resumed elsewhere; and a level-2 node answers its whole parent chain in one statement.
func TestSubtreeRestrictedRuntimeCursorBindingAndParentChain(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var children []uuid.UUID
	var grandchild uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		children = []uuid.UUID{f.addSpace(t, ctx, tx, &f.root, nil, "closed"), f.addSpace(t, ctx, tx, &f.root, nil, "closed")}
		grandchild = f.addSpace(t, ctx, tx, &children[0], nil, "inherit")
	})
	var chain struct {
		Data struct {
			Node struct {
				Depth  int `json:"depth"`
				Parent struct {
					ID     uuid.UUID `json:"id"`
					Parent struct {
						ID     uuid.UUID                    `json:"id"`
						About  struct{ DisplayName string } `json:"about"`
						Parent json.RawMessage              `json:"parent"`
					} `json:"parent"`
				} `json:"parent"`
			} `json:"node"`
		} `json:"data"`
		Errors     []any `json:"errors"`
		Extensions struct {
			SQL int `json:"sqlQueries"`
		} `json:"extensions"`
	}
	before := f.trace.reads.Load()
	chainQuery := `query($id:UUID!){node(id:$id){... on Space{depth parent{id parent{id about{displayName} parent{id}}}}}}`
	f.post(t, f.actor, chainQuery, map[string]any{"id": grandchild}, &chain)
	require.Empty(t, chain.Errors)
	t.Logf("node parent chain: %d SQL statements", chain.Extensions.SQL)
	require.LessOrEqual(t, chain.Extensions.SQL, testkit.Budget(t, chainQuery).MaxSQL)
	require.Equal(t, int64(1), f.trace.reads.Load()-before, "the parent chain rides the one point statement")
	require.Equal(t, 2, chain.Data.Node.Depth, "the space's own depth, not the depth below the read's root")
	require.Equal(t, children[0], chain.Data.Node.Parent.ID)
	require.Equal(t, f.root, chain.Data.Node.Parent.Parent.ID)
	require.Equal(t, "Actual public root", chain.Data.Node.Parent.Parent.About.DisplayName)
	require.JSONEq(t, `null`, string(chain.Data.Node.Parent.Parent.Parent), "a top-level space has no parent space")

	visitor := app.ActorContext{Anonymous: true}
	first := f.subtree(t, visitor, nil)
	require.Len(t, first.ids(t), 1, "a private child under a public top shows the visitor its face")
	t.Logf("subtree page: %d SQL statements", first.Extensions.SQL)
	cursor := first.Data.Subtree.PageInfo.After
	require.Len(t, f.subtree(t, visitor, map[string]any{"after": cursor}).ids(t), 1, "the cursor resumes while its row is listed")
	creator := f.subtree(t, f.actor, nil).Data.Subtree.PageInfo.After
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": creator}).refused(t), "another actor's cursor")
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"depth": 2, "after": cursor}).refused(t), "another request's cursor")
	raw, err := base64.RawURLEncoding.DecodeString(*cursor)
	require.NoError(t, err)
	trailing := base64.RawURLEncoding.EncodeToString(append(raw, " {}"...))
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": trailing}).refused(t), "one envelope, then trailing JSON")
	envelope := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	envelope["order"] = "id"
	raw, err = json.Marshal(envelope)
	require.NoError(t, err)
	reordered := base64.RawURLEncoding.EncodeToString(raw)
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": reordered}).refused(t), "another order's cursor")
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": "not base64!"}).refused(t), "a cursor that is no envelope")
	envelope["order"], envelope["id"] = "preorder", grandchild
	raw, err = json.Marshal(envelope)
	require.NoError(t, err)
	forged := base64.RawURLEncoding.EncodeToString(raw)
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": forged}).refused(t), "a row outside the read's depth")
	for _, kinds := range [][]string{{"richtext"}, {}} {
		require.Empty(t, f.subtree(t, visitor, map[string]any{"kinds": kinds}).ids(t), "spaces carry no kind, so a kind filter keeps none")
	}
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"kinds": []string{"no-such-kind"}}).refused(t))

	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'closed')::authz_scalar WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, f.root)
		require.NoError(t, err)
	})
	require.Equal(t, "VALIDATION", f.subtree(t, visitor, map[string]any{"after": cursor}).refused(t), "a private child under a private top is no longer the visitor's")
	require.Empty(t, f.subtree(t, visitor, nil).ids(t), "the root stays disclosed as a face; its private children are gone")
}

// Children follow UUID order within one level and pre-order deeper, whatever their
// creation order; one statement walks past hidden runs before and after a listed row, and a walk that spends its visit
// budget before first+1 listed rows is refused explicitly, never cut short.
func TestSubtreeRestrictedRuntimePreorderRefillAndBudget(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	prefix := uuid.New()
	id := func(branch, n byte) *uuid.UUID {
		value := prefix
		value[14], value[15] = branch, n
		return &value
	}
	var order, refill, budget, hidden uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		hidden = f.addSpace(t, ctx, tx, new(f.addSpace(t, ctx, tx, nil, nil, "closed")), nil, "inherit")
		for n := byte(1); n <= 15; n++ {
			f.addPost(t, ctx, tx, hidden, id(4, n), "draft")
		}
		order, refill, budget = f.addSpace(t, ctx, tx, nil, nil, "inherit"), f.addSpace(t, ctx, tx, &f.root, nil, "inherit"), f.addSpace(t, ctx, tx, &f.root, nil, "inherit")
		f.addSpace(t, ctx, tx, &order, id(1, 20), "inherit")
		f.addSpace(t, ctx, tx, new(f.addSpace(t, ctx, tx, &order, id(1, 10), "inherit")), id(1, 30), "inherit")
		for n := byte(1); n <= 8; n++ {
			if n%4 == 0 {
				f.addSpace(t, ctx, tx, &refill, id(2, n), "inherit")
			} else {
				f.addPost(t, ctx, tx, refill, id(2, n), "draft")
			}
		}
		for n := byte(1); n <= 20; n++ {
			if n == 1 || n == 20 {
				f.addSpace(t, ctx, tx, &budget, id(3, n), "inherit")
			} else {
				f.addPost(t, ctx, tx, budget, id(3, n), "draft")
			}
		}
	})
	visitor := app.ActorContext{Anonymous: true}
	read := func(variables map[string]any) subtreeResponse { return f.subtree(t, visitor, variables) }
	require.Equal(t, []uuid.UUID{order, *id(1, 10), *id(1, 30), *id(1, 20)},
		read(map[string]any{"root": order, "depth": 2, "include": true, "first": 10}).ids(t))
	require.Equal(t, []uuid.UUID{order, *id(1, 10), *id(1, 20)}, read(map[string]any{"root": order, "include": true, "first": 10}).ids(t))
	page := read(map[string]any{"root": refill})
	require.Equal(t, []uuid.UUID{*id(2, 4)}, page.ids(t), "three hidden drafts, then the first listed row")
	require.True(t, page.Data.Subtree.PageInfo.HasNext)
	page = read(map[string]any{"root": refill, "after": page.Data.Subtree.PageInfo.After})
	require.Equal(t, []uuid.UUID{*id(2, 8)}, page.ids(t), "three more hidden drafts, then the next listed row")
	require.False(t, page.Data.Subtree.PageInfo.HasNext)
	require.Equal(t, 2, page.Extensions.SQL, "the bound scope and one statement for all batches")
	require.Equal(t, "VISIT_BUDGET_EXHAUSTED", read(map[string]any{"root": budget}).refused(t), "the second visible row lies beyond the 14-node visit budget")
	require.Equal(t, []uuid.UUID{*id(3, 1), *id(3, 20)}, read(map[string]any{"root": budget, "first": 2}).ids(t),
		"the final batch spends the remaining visit budget after a shorter refill")
	empty := read(map[string]any{"root": budget, "kinds": []string{}})
	require.Empty(t, empty.Errors, "an explicit empty kinds set lists nothing and visits nothing, even under the exhausting shape")
	require.NotNil(t, empty.Data.Subtree)
	require.Empty(t, empty.ids(t))
	for _, root := range []uuid.UUID{hidden, uuid.New()} {
		for _, variables := range []map[string]any{{"root": root}, {"root": root, "kinds": []string{}}} {
			answer := read(variables)
			require.Empty(t, answer.Errors, "a hidden root over an exhausting shape and an unknown root are the same null")
			require.Nil(t, answer.Data.Subtree)
		}
	}
}

// With a kinds filter and a cursor, F2's admission-only batch of 0 decides the root and the cursor first; the cursor
// row's kind is read after it: a row outside the kinds is refused with nothing walked, a row inside them walks on.
func TestSubtreeRestrictedRuntimeCursorOutsideKinds(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	prefix := uuid.New()
	id := func(n byte) *uuid.UUID {
		value := prefix
		value[15] = n
		return &value
	}
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		f.addSpace(t, ctx, tx, &f.root, id(1), "inherit")
		f.addPost(t, ctx, tx, f.root, id(2), "published")
		f.addPost(t, ctx, tx, f.root, id(3), "published")
	})
	store := registeredStore(t, pgscope.New(f.runtime))
	ctx := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	for _, tc := range []struct {
		after    *uuid.UUID
		kinds    []string
		admitted bool
		rows     []uuid.UUID
	}{
		{id(1), []string{"text"}, false, nil},
		{id(1), nil, true, []uuid.UUID{*id(2)}},
		{id(2), []string{"text"}, true, []uuid.UUID{*id(3)}},
	} {
		before := f.trace.reads.Load()
		listing, err := store.ReadSubtreePage(ctx, app.SubtreeQuery{Root: f.root, MaxDepth: 1, RequireRoot: true, Kinds: tc.kinds}, tc.after, nil, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), f.trace.reads.Load()-before)
		require.True(t, listing.RootVisible)
		require.Equal(t, tc.admitted, listing.CursorValid)
		require.Equal(t, tc.rows, listing.Rows[:min(1, len(listing.Rows))])
	}
}

// The anonymous viewer can read the public parent and has READ_META on its private child.
// Legacy exposes membership on About (space.about.resolver.fields.ts:107-117).
// The face includes the member count and leads; the visitor sees their own empty role list.
func TestNodeRestrictedRuntimeSeedFaceMasks(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var child uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		child = f.addSpace(t, ctx, tx, &f.root, nil, "closed")
		_, err := tx.Exec(ctx, `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
 SELECT t.id,$1,'phase','{"display_label":"Phase","selection":"one","visible":true,"order":0}'
 FROM attribute_type t WHERE t.namespace='core' AND t.name='classification' RETURNING id),
 c AS (INSERT INTO choice(choice_set_id,value,sort_order) SELECT s.id,v.value,v.o FROM s,(VALUES('Explore',0),('Build',1)) v(value,o) RETURNING id,value)
 INSERT INTO label(entity_id,value_id) SELECT $1,c.id FROM c WHERE c.value='Build'`, child)
		require.NoError(t, err)
	})
	query := `query($id:UUID!){node(id:$id){... on Space{id handle url kind status depth tags isContentPublic about{displayName tagline}
 parent{id} memberCount membership{roles} leads{id} can{read} classifications{label values{value} selected{value}}}}}`
	read := func(actor app.ActorContext) map[string]any {
		var result struct {
			Data struct {
				Node map[string]any `json:"node"`
			} `json:"data"`
			Errors []any `json:"errors"`
		}
		f.post(t, actor, query, map[string]any{"id": child}, &result)
		require.Empty(t, result.Errors)
		return result.Data.Node
	}
	face, full := read(app.ActorContext{Anonymous: true}), read(f.actor)
	for _, node := range []map[string]any{face, full} {
		require.Equal(t, child.String(), node["id"])
		require.Equal(t, "SPACE", node["kind"])
		require.InDelta(t, 1, node["depth"], 0)
		require.Equal(t, f.root.String(), node["parent"].(map[string]any)["id"])
		require.Equal(t, "Actual stored child", node["about"].(map[string]any)["displayName"])
		require.NotNil(t, node["handle"])
		require.NotNil(t, node["url"])
	}
	require.Equal(t, false, face["can"].(map[string]any)["read"], "the face holds READ_META, not READ")
	require.Equal(t, true, full["can"].(map[string]any)["read"])
	require.Equal(t, float64(1), face["memberCount"])
	require.Equal(t, full["memberCount"], face["memberCount"])
	require.Equal(t, map[string]any{"roles": []any{}}, face["membership"])
	require.NotNil(t, full["membership"])
	require.Equal(t, full["leads"], face["leads"], "leads sit at the face privilege READ_META")
	require.NotEmpty(t, face["leads"])
	require.Equal(t, []any{map[string]any{"label": "Phase", "values": []any{map[string]any{"value": "Explore"}, map[string]any{"value": "Build"}},
		"selected": []any{map[string]any{"value": "Build"}}}}, face["classifications"], "classifications sit at the face privilege READ_META")
	require.Equal(t, full["classifications"], face["classifications"])

	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		tag, err := tx.Exec(ctx, `DELETE FROM grant_rule g USING criterion c WHERE g.criterion=c.id
 AND g.target_type='space' AND g.privilege='READ_META' AND c.subject_match='audience' AND c.audience='anonymous'`)
		require.NoError(t, err)
		require.Positive(t, tag.RowsAffected())
	})
	f.runtime.Reset()
	require.Nil(t, read(app.ActorContext{Anonymous: true}), "without READ_META the visitor cannot read the space or count")
}

// The declared nesting is data: with the (space, space) max_depth raised to 3, a level-3 space answers its own depth,
// its parent chain to the top with the top's banner by id, a four-level pre-order subtree carrying that banner, and the
// admitted level-2 chain gives the canonical url; the level-3 header's banner, selected alone, is the root's. With
// anonymous grants on levels 2 and 3 below an undisclosed level 1, the visitor's chain stops at level 1: level 2 has no
// parent and no url, level 3 keeps its disclosed parent but gets neither url nor root banner.
func TestNodeRestrictedRuntimeDeeperNestingRootBannerAndUndisclosedParent(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var chain []uuid.UUID
	var banner uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `UPDATE entity_type_allowed_hierarchy SET max_depth=3 WHERE parent_type='space' AND child_type='space'`)
		require.NoError(t, err)
		chain = append(make([]uuid.UUID, 0, 4), f.addSpace(t, ctx, tx, nil, nil, "closed"))
		for _, policy := range []string{"closed", "inherit", "inherit"} {
			chain = append(chain, f.addSpace(t, ctx, tx, &chain[len(chain)-1], nil, policy))
		}
		hash := sha256.Sum256([]byte("root banner " + uuid.NewString()))
		_, err = tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(entity_bucket($1),$2,'image/png',4,'banner.png',$3,'{"format":"png","format_version":1}') RETURNING id`, chain[0], hash[:], f.actor.Requester).Scan(&banner))

		for _, statement := range []string{`UPDATE file SET owner_entity_id=$1::uuid WHERE id=$2::uuid`,
			`UPDATE profile SET banner_file_id=$2::uuid,banner_alt='Root banner' WHERE entity_id=$1::uuid`} {
			_, err = tx.Exec(ctx, statement, chain[0], banner)
			require.NoError(t, err)
		}
		for _, granted := range chain[2:] {
			_, err = tx.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='anonymous' ORDER BY c.id LIMIT 1`, granted)
			require.NoError(t, err)
		}
	})
	read := func(actor app.ActorContext, query string, id uuid.UUID) map[string]any {
		var result struct {
			Data struct {
				Node map[string]any `json:"node"`
			} `json:"data"`
			Errors []any `json:"errors"`
		}
		f.post(t, actor, query, map[string]any{"id": id}, &result)
		require.Empty(t, result.Errors)
		return result.Data.Node
	}
	field := func(node any, path ...string) any {
		for _, name := range path {
			node = node.(map[string]any)[name]
		}
		return node
	}
	deep := `query($id:UUID!){node(id:$id){... on Space{depth url about{facets { namespace name value }} parent{id parent{id parent{id url about{facets { namespace name value }} parent{id}}}}}}}`
	before := f.trace.reads.Load()
	full := read(f.actor, deep, chain[3])
	require.Equal(t, int64(1), f.trace.reads.Load()-before, "the chain and the root banner ride the one point statement")
	require.InDelta(t, 3, full["depth"], 0)
	require.Equal(t, chain[2].String(), field(full, "parent", "id"))
	require.Equal(t, chain[1].String(), field(full, "parent", "parent", "id"))
	top := field(full, "parent", "parent", "parent")
	require.Equal(t, chain[0].String(), field(top, "id"))
	require.Nil(t, imageFromAbout(full["about"], "banner"), "the child has no stored banner")
	require.Equal(t, banner.String(), imageFromAbout(field(top, "about"), "banner")["file_id"], "the header reads the visible root ancestor")
	require.Equal(t, "Root banner", imageFromAbout(field(top, "about"), "banner")["alt"])
	require.Nil(t, field(top, "parent"))
	bannerOnly := `query($id:UUID!){node(id:$id){... on Space{about{facets { namespace name value }}}}}`
	require.Nil(t, imageFromAbout(read(f.actor, bannerOnly, chain[3])["about"], "banner"))
	handles := read(f.actor, `query($id:UUID!){node(id:$id){... on Space{url handle parent{handle parent{handle}}}}}`, chain[2])
	require.Equal(t, "/"+field(handles, "parent", "parent", "handle").(string)+"/challenges/"+field(handles, "parent", "handle").(string)+
		"/opportunities/"+field(handles, "handle").(string), handles["url"], "the admitted chain gives the canonical url")
	var page struct {
		Data struct {
			Subtree struct {
				Edges []struct {
					Node struct {
						ID    uuid.UUID `json:"id"`
						About *struct {
							Facets metaResponseFacets
						} `json:"about"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"subtree"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	f.post(t, f.actor, `query($root:UUID!){subtree(root:$root,maxDepth:3,includeRoot:true,first:10){edges{node{id ... on Space{about{facets { namespace name value }}}}}}}`,
		map[string]any{"root": chain[0]}, &page)
	require.Empty(t, page.Errors)
	require.Len(t, page.Data.Subtree.Edges, 4)
	for i, edge := range page.Data.Subtree.Edges {
		require.Equal(t, chain[i], edge.Node.ID, "pre-order down the chain")
	}
	require.Equal(t, banner.String(), page.Data.Subtree.Edges[0].Node.About.Facets.image("banner")["file_id"])
	visitor := app.ActorContext{Anonymous: true}
	second := read(visitor, `query($id:UUID!){node(id:$id){... on Space{depth url parent{id}}}}`, chain[2])
	require.InDelta(t, 2, second["depth"], 0)
	require.Nil(t, second["url"], "no path through the undisclosed parent, where the admitted chain has one")
	require.Nil(t, second["parent"])
	third := read(visitor, deep, chain[3])
	require.InDelta(t, 3, third["depth"], 0)
	require.Equal(t, chain[2].String(), field(third, "parent", "id"))
	require.Nil(t, field(third, "parent", "parent"), "the chain stops at the undisclosed level 1")
	require.Nil(t, third["url"], "a disclosed parent, but the route root cannot be reached")
	require.Nil(t, imageFromAbout(read(visitor, bannerOnly, chain[3])["about"], "banner"), "a child never gets the ancestor slot")
	// Each image leaf keeps its own declared tier, the root's for a root-sourced banner: with banner.alt declared READ and
	// level 1 shown to the visitor by its face, a face-only reader gets the banner without its alt, the creator both.
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `UPDATE entity_type_config SET read_field_privileges=ARRAY(SELECT ROW(r.field,CASE WHEN r.field='banner.alt'
 THEN 'READ'::authz_privilege ELSE r.privilege END)::authz_read_field_privilege FROM unnest(read_field_privileges) r) WHERE entity_type='space'`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ_META',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='anonymous' ORDER BY c.id LIMIT 1`, chain[1])
		require.NoError(t, err)
	})
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.runtime), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry) // ReadMeta's definitions load at startup: the changed declaration reads as after a restart
	leaves := `query($id:UUID!){node(id:$id){... on Space{about{facets { namespace name value }}}}}`
	for _, c := range []struct {
		actor app.ActorContext
		id    uuid.UUID
		alt   any
	}{{visitor, chain[0], nil}, {f.actor, chain[0], "Root banner"}} {
		node := read(c.actor, leaves, c.id)
		require.Equal(t, banner.String(), imageFromAbout(node["about"], "banner")["file_id"], "the banner by its own tier")
		require.Equal(t, c.alt, imageFromAbout(node["about"], "banner")["alt"], "banner.alt by its own tier")
	}
}

// Each row's images by its own tiers (ReadMeta's image ids): a parent's image beside the child's answers the parent's own,
// and an unset configured slot on the parent is null.
func TestNodeRestrictedRuntimeImageLeavesStayOnTheirOwner(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var root, child, avatar uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		root = f.addSpace(t, ctx, tx, nil, nil, "inherit")
		child = f.addSpace(t, ctx, tx, &root, nil, "closed")
		hash := sha256.Sum256([]byte("child avatar " + uuid.NewString()))
		_, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(entity_bucket($1),$2,'image/png',4,'avatar.png',$3,'{"format":"png","format_version":1}') RETURNING id`, child, hash[:], f.actor.Requester).Scan(&avatar))

		for _, statement := range []string{`UPDATE file SET owner_entity_id=$1::uuid WHERE id=$2::uuid`, `UPDATE profile SET avatar_file_id=$2::uuid WHERE entity_id=$1::uuid`} {
			_, err = tx.Exec(ctx, statement, child, avatar)
			require.NoError(t, err)
		}
	})
	send := func(query string) (node map[string]any, codes []string) {
		var result struct {
			Data   struct{ Node map[string]any }
			Errors []struct{ Extensions struct{ Code string } }
		}
		f.post(t, app.ActorContext{Anonymous: true}, query, map[string]any{"id": child}, &result)
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return result.Data.Node, codes
	}
	parented, codes := send(`query($id: UUID!) { node(id: $id) { ... on Space {
		about { facets { namespace name value } }
		parent { about { facets { namespace name value } } }
	} } }`)
	require.Empty(t, codes)
	require.Equal(t, avatar.String(), imageFromAbout(parented["about"], "avatar")["file_id"])
	require.Nil(t, imageFromAbout(parented["parent"].(map[string]any)["about"], "avatar"))
}

// One request mixes node types: the space, the user, the organization and the post each at what the visitor may see (a
// post at its face since the seed declares post read_meta_fields '{}'); a space under a hidden top is
// null for the visitor, and the hidden top's subtree is a disclosed empty page.
func TestNodeRestrictedRuntimeMixedTypesAndHiddenContext(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	var organization, post, top, hidden uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'organization_id')::uuid FROM (SELECT create_organization(NULL,'Actual organization',
 p_created_by=>$1) g) created`, f.actor.Requester).Scan(&organization))
		post = f.addPost(t, ctx, tx, f.root, nil, "published")
		top = f.addSpace(t, ctx, tx, nil, nil, "closed")
		hidden = f.addSpace(t, ctx, tx, &top, nil, "inherit")
	})
	visitor := app.ActorContext{Anonymous: true}
	var mixed struct {
		Data struct {
			Space, User  *struct{ ID, EntityType string }
			Organization *struct{ ID uuid.UUID }
			Post, Hidden json.RawMessage
		} `json:"data"`
		Errors []struct {
			Path       []any
			Extensions struct{ Code string }
		} `json:"errors"`
	}
	f.post(t, visitor, `query($space:UUID!,$user:UUID!,$organization:UUID!,$post:UUID!,$hidden:UUID!){space:node(id:$space){id entityType}
 user:node(id:$user){id entityType} organization:node(id:$organization){id} post:node(id:$post){id} hidden:node(id:$hidden){id}}`,
		map[string]any{"space": f.root, "user": f.actor.Requester, "organization": organization, "post": post, "hidden": hidden}, &mixed)
	require.Equal(t, "space", mixed.Data.Space.EntityType)
	require.Equal(t, "user", mixed.Data.User.EntityType)
	require.JSONEq(t, `null`, string(mixed.Data.Hidden), "a space under a hidden top is null, like an unknown id")
	refused := map[string]string{}
	for _, e := range mixed.Errors {
		refused[fmt.Sprint(e.Path[0])] = e.Extensions.Code
	}
	require.Equal(t, organization, mixed.Data.Organization.ID, "an organization is an actor face")
	// post read_meta_fields '{}': a post is served at its face, its identity plus its own READ
	require.Empty(t, refused)
	require.JSONEq(t, `{"id":"`+post.String()+`"}`, string(mixed.Data.Post), "a post is served at its face")
	var user struct {
		Errors     []any `json:"errors"`
		Extensions struct {
			SQL int `json:"sqlQueries"`
		} `json:"extensions"`
	}
	userQuery := `query($id:UUID!){node(id:$id){id entityType}}`
	f.post(t, visitor, userQuery, map[string]any{"id": f.actor.Requester}, &user)
	require.Empty(t, user.Errors)
	t.Logf("node of a user: %d SQL statements", user.Extensions.SQL)
	require.LessOrEqual(t, user.Extensions.SQL, testkit.Budget(t, userQuery).MaxSQL)
	require.Empty(t, f.subtree(t, visitor, map[string]any{"root": top}).ids(t), "the hidden top's face, with no child disclosed")
}

// A Space with Post and Space children: the type filter chooses the returned nodes before any fault is raised, so a
// sibling the request did not ask for cannot fail the read; without the filter a Post is served at its face
// (post read_meta_fields '{}').
func TestSubtreeRestrictedRuntimeTypeFilterBeforeFaults(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	tx, err := f.owner.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	children := []uuid.UUID{uuid.New(), uuid.New()}
	for i := range children {
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,$3,
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',
 NULL,$4)`, f.root,
			"sibling-"+children[i].String(), "Actual stored sibling", f.actor.Requester).Scan(&children[i]))
	}
	posts := map[uuid.UUID]uuid.UUID{}
	for _, parent := range []uuid.UUID{f.root, children[0]} {
		// The post status is its draft_filter fact, published by default.
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types)
 VALUES(create_entity_with_profile('post',$1,NULL,'Actual stored post',NULL,NULL,$2),'text',ARRAY['post']) RETURNING id`, parent, f.actor.Requester).Scan(&id))
		posts[parent] = id
	}
	postChild := posts[children[0]]
	require.NoError(t, tx.Commit(t.Context()))
	slices.SortFunc(children, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	query := `query($root:UUID!,$types:[String!]){subtree(root:$root,maxDepth:1,includeRoot:false,types:$types,first:10){
 pageInfo{hasNextPage} edges{node{id ... on Space{about{displayName}}}}
 }}`
	for _, tc := range []struct {
		name     string
		root     uuid.UUID
		types    []string
		expected []uuid.UUID
	}{
		{name: "space siblings beside a post", root: f.root, types: []string{"space"}, expected: children},
		{name: "only a post child is a true empty page", root: children[0], types: []string{"space"}, expected: []uuid.UUID{}},
		{name: "an unfiltered post child is served at its face", root: children[0], expected: []uuid.UUID{postChild}},
	} {
		for _, actor := range []app.ActorContext{{Anonymous: true}, f.actor} {
			t.Run(tc.name, func(t *testing.T) {
				before := f.trace.reads.Load()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
				}))
				defer server.Close()
				body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": tc.root, "types": tc.types}})
				require.NoError(t, err)
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
				require.NoError(t, err)
				var result struct {
					Errors []any `json:"errors"`
					Data   *struct {
						Subtree *struct {
							Edges []struct {
								Node struct{ ID uuid.UUID } `json:"node"`
							} `json:"edges"`
							PageInfo struct {
								HasNext bool `json:"hasNextPage"`
							} `json:"pageInfo"`
						} `json:"subtree"`
					} `json:"data"`
				}
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.NoError(t, response.Body.Close())
				require.Equal(t, int64(1), f.trace.reads.Load()-before)
				if cause := f.trace.cause.Load(); cause != nil {
					t.Logf("SQLSTATE %s: %s", cause.Code, cause.Message)
				}
				require.Empty(t, result.Errors)
				require.NotNil(t, result.Data)
				require.NotNil(t, result.Data.Subtree)
				actual := make([]uuid.UUID, 0, len(result.Data.Subtree.Edges))
				for _, edge := range result.Data.Subtree.Edges {
					actual = append(actual, edge.Node.ID)
				}
				require.Equal(t, tc.expected, actual)
				require.False(t, result.Data.Subtree.PageInfo.HasNext)
			})
		}
	}
}

// Query.subtree from the platform root answers its readable spaces with their children as rows of the same page, for an
// anonymous visitor too: the platform node needs no visibility of its own (legacy listed spaces to anonymous visitors).
// A private top-level space shows the visitor its face (the face tier, as legacy's explorer shows a private space's
// card), never what lies under it; a member reads its private ones. Every other root keeps the hidden-and-unknown null.
func TestSubtreeFromThePlatformRootListsTheReadableSpacesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	var publicChild, privateChild, privateRootChild uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		publicChild = f.addSpace(t, ctx, tx, &f.root, nil, "inherit")
		privateChild = f.addSpace(t, ctx, tx, &f.root, nil, "closed")
		privateRootChild = f.addSpace(t, ctx, tx, &f.privateRoot, nil, "inherit")
	})
	const query = `query($root:UUID!){subtree(root:$root,maxDepth:2,includeRoot:false,types:["space"],first:100){edges{node{id
 ... on Space{about{displayName}}}}}}`
	read := func(actor app.ActorContext, root uuid.UUID) (names map[uuid.UUID]string, answered bool) {
		var result struct {
			Data struct {
				Subtree *struct {
					Edges []struct {
						Node struct {
							ID    uuid.UUID `json:"id"`
							About struct {
								DisplayName string `json:"displayName"`
							} `json:"about"`
						} `json:"node"`
					} `json:"edges"`
				} `json:"subtree"`
			} `json:"data"`
			Errors     []any `json:"errors"`
			Extensions struct {
				SQL int `json:"sqlQueries"`
			} `json:"extensions"`
		}
		f.post(t, actor, query, map[string]any{"root": root}, &result)
		require.Empty(t, result.Errors)
		require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, query).MaxSQL, "one request within the subtree budget")
		if result.Data.Subtree == nil {
			return nil, false
		}
		names = map[uuid.UUID]string{}
		for _, edge := range result.Data.Subtree.Edges {
			names[edge.Node.ID] = edge.Node.About.DisplayName
		}
		return names, true
	}
	visitor, answered := read(app.ActorContext{Anonymous: true}, entity.PlatformID)
	require.True(t, answered, "the platform root answers an anonymous visitor")
	require.ElementsMatch(t, []uuid.UUID{f.root, publicChild, privateChild, f.privateRoot}, slices.Collect(maps.Keys(visitor)))
	require.Equal(t, "Actual private root", visitor[f.privateRoot], "a private top-level space shows its face")
	require.NotContains(t, visitor, privateRootChild, "nothing under a space the visitor only sees the face of")
	member, answered := read(f.actor, entity.PlatformID)
	require.True(t, answered)
	require.ElementsMatch(t, []uuid.UUID{f.root, publicChild, privateChild, f.privateRoot, privateRootChild}, slices.Collect(maps.Keys(member)))
	_, answered = read(app.ActorContext{Anonymous: true}, uuid.New())
	require.False(t, answered, "an unknown root other than the platform is still null")
}

// TestSubtreeStopAtListsAChildSpaceAsItsFaceAndNeverItsContents is the space page's one tree read:
// with stopAt: ["space"] a space's subtree answers its own posts and each child space as its
// face row, never a child space's posts; without stopAt the same read enters the child space.
func TestSubtreeStopAtListsAChildSpaceAsItsFaceAndNeverItsContents(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	prefix := uuid.New()
	id := func(last byte) *uuid.UUID {
		value := prefix
		value[15] = last
		return &value
	}
	var child, post, nestedPost uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		child = f.addSpace(t, ctx, tx, &f.root, id(0), "inherit")
		post = f.addPost(t, ctx, tx, f.root, id(1), "published")
		nestedPost = f.addPost(t, ctx, tx, child, id(2), "published")
	})
	query := `query($root:UUID!,$types:[String!],$stop:[String!],$first:Int,$after:String){
	  subtree(root:$root,maxDepth:2,types:$types,stopAt:$stop,first:$first,after:$after){
	    edges{node{id}} pageInfo{endCursor hasNextPage}
	  }}`
	read := func(actor app.ActorContext, types, stop []string, first int, after *string) (result subtreeResponse) {
		f.post(t, actor, query, map[string]any{"root": f.root, "types": types, "stop": stop, "first": first, "after": after}, &result)
		return result
	}
	stop := []string{"space"}
	postOnly := []string{"post"}
	postAndSpace := []string{"post", "space"}
	for _, actor := range []app.ActorContext{{Anonymous: true}, f.actor} {
		boundaryPage := read(actor, postAndSpace, stop, 1, nil)
		require.Equal(t, []uuid.UUID{child}, boundaryPage.ids(t))
		require.True(t, boundaryPage.Data.Subtree.PageInfo.HasNext)
		boundary := boundaryPage.Data.Subtree.PageInfo.After
		require.NotNil(t, boundary)
		require.Equal(t, []uuid.UUID{post}, read(actor, postAndSpace, stop, 1, boundary).ids(t), "continue at the sibling after the selected boundary")

		onlyPost := read(actor, postOnly, stop, 10, nil)
		require.Equal(t, []uuid.UUID{post}, onlyPost.ids(t), "an unselected type neither appears nor admits its subtree")
		require.Contains(t, read(actor, postOnly, nil, 10, nil).ids(t), nestedPost, "without stopAt the read enters the child space")

		// Keep the scope of this request and use the boundary position an older reader could issue.
		stale := subtreeCursorAt(t, onlyPost.Data.Subtree.PageInfo.After, child)
		require.Equal(t, "VALIDATION", read(actor, postOnly, stop, 10, stale).refused(t))
	}
}

func TestWelcomeWalkSkipsIntermediaryAndKeepsItsOwnCursor(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	prefix := uuid.New()
	id := func(last byte) *uuid.UUID {
		value := prefix
		value[15] = last
		return &value
	}
	var first, nested, last uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		first = f.addPost(t, ctx, tx, f.root, id(0), "published")
		child := f.addSpace(t, ctx, tx, &f.root, id(1), "inherit")
		nested = f.addPost(t, ctx, tx, child, id(2), "published")
		last = f.addPost(t, ctx, tx, f.root, id(3), "published")
	})
	body := `(root:$root,maxDepth:2,types:["post"],first:1,after:$after){
	  edges{node{id}} pageInfo{endCursor hasNextPage}
	}`
	read := func(field string, after *string) (result subtreeResponse) {
		query := `query($root:UUID!,$after:String){` + field + body + `}`
		f.post(t, app.ActorContext{Anonymous: true}, query, map[string]any{"root": f.root, "after": after}, &result)
		return result
	}
	start := read("subtree:walk", nil)
	require.Equal(t, []uuid.UUID{first}, start.ids(t))
	require.True(t, start.Data.Subtree.PageInfo.HasNext)
	walkCursor := start.Data.Subtree.PageInfo.After
	require.NotNil(t, walkCursor)
	tail := read("subtree:walk", walkCursor)
	require.Equal(t, []uuid.UUID{last}, tail.ids(t))
	require.False(t, tail.Data.Subtree.PageInfo.HasNext)
	tree := read("subtree", nil)
	require.Equal(t, []uuid.UUID{first}, tree.ids(t))
	treeCursor := tree.Data.Subtree.PageInfo.After
	require.NotNil(t, treeCursor)
	require.Equal(t, []uuid.UUID{nested}, read("subtree", treeCursor).ids(t))
	require.Equal(t, "VALIDATION", read("subtree", walkCursor).refused(t))
	require.Equal(t, "VALIDATION", read("subtree:walk", treeCursor).refused(t))
	require.Equal(t, "VALIDATION", read("subtree:walk", subtreeCursorAt(t, walkCursor, nested)).refused(t))
}

func subtreeCursorAt(t *testing.T, cursor *string, id uuid.UUID) *string {
	t.Helper()
	require.NotNil(t, cursor)
	raw, err := base64.RawURLEncoding.DecodeString(*cursor)
	require.NoError(t, err)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal(raw, &envelope))
	envelope["id"] = id
	raw, err = json.Marshal(envelope)
	require.NoError(t, err)
	position := base64.RawURLEncoding.EncodeToString(raw)
	return &position
}
