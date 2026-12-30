package graphql_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestActorFacesByIDOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	ctx := t.Context()
	var public, hidden uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Visible VC','generic','{}','none',
 p_created_by=>$2)->>'agent_id')::uuid`, f.account, f.admin).Scan(&public))
	tag, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'everyone')::authz_scalar
 WHERE entity_id=$1 AND fact_id='who_may_read'`, public)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Unrelated guest',$1,now()+interval '1 hour')`,
		uuid.NewString()).Scan(&hidden))
	unknown := uuid.New()
	expected := map[uuid.UUID]string{f.admin: "/user/", f.org: "/organization/", public: "/vc/"}
	for id, prefix := range expected {
		var handle string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, id).Scan(&handle))
		expected[id] = prefix + handle
	}
	trace := &nodeAboutTrace{}
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: &app.ActorDirectory{Repo: store, Reader: store}}}}), true, false)
	member := app.ActorContext{Requester: f.member, Effective: f.member}
	const document = `query CommentAuthors($ids:[UUID!]!, $types:[String!], $first:Int, $after:String) {
 actors(filter:{ids:$ids, types:$types}, first:$first, after:$after) {
  edges { node { id url about {displayName facets(namespace:"profile",names:["avatar"]) {namespace name value}} } }
  pageInfo {endCursor hasNextPage}
 }
}`
	type answer struct {
		Data struct {
			Actors struct {
				Edges []struct {
					Node struct {
						ID    uuid.UUID
						URL   string
						About struct {
							DisplayName string
							Facets      []struct{ Namespace, Name string }
						}
					}
				}
				PageInfo struct {
					EndCursor   string
					HasNextPage bool
				}
			}
		}
		Errors     []json.RawMessage
		Extensions struct {
			SQL      int `json:"sqlQueries"`
			Controls int `json:"sqlControls"`
		}
	}
	ask := func(ids []uuid.UUID, first int, after string, types ...string) (result answer) {
		t.Helper()
		vars := map[string]any{"ids": ids, "types": types}
		if first != 0 {
			vars["first"] = first
		}
		if after != "" {
			vars["after"] = after
		}
		body, err := json.Marshal(map[string]any{"query": document, "variables": vars})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, member), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		reads, started := trace.reads.Load(), time.Now()
		handler.ServeHTTP(response, request)
		t.Logf("actor ids=%d wall=%s bytes=%d", len(ids), time.Since(started), response.Body.Len())
		require.Equal(t, http.StatusOK, response.Code)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors)
		if len(ids) == 0 {
			require.Equal(t, reads, trace.reads.Load())
			require.Zero(t, result.Extensions.SQL)
		} else {
			// a batch above its page reads its ids' creation keys first; these pages fill from their first span
			keys := 0
			if first != 0 && len(ids) > first {
				keys = 1
			}
			require.Equal(t, reads+1, trace.reads.Load(), "one ReadSubtreePage for the entire ID list")
			if reads == 0 {
				require.Contains(t, []int{2 + keys, 3 + keys}, result.Extensions.SQL, "allow the cold connection's codec load")
			} else {
				require.Equal(t, 2+keys, result.Extensions.SQL, "one bind, the keys above a page and one reader")
			}
			require.Equal(t, 2, result.Extensions.Controls)
		}
		return result
	}
	ids := []uuid.UUID{hidden, unknown, public, f.org, f.admin, public}
	result := ask(ids, 20, "").Data.Actors
	require.Len(t, result.Edges, 3)
	for _, edge := range result.Edges {
		n := edge.Node
		require.Contains(t, expected, n.ID)
		require.Equal(t, expected[n.ID], n.URL)
		require.NotEmpty(t, n.About.DisplayName)
		require.Len(t, n.About.Facets, 1)
		require.Equal(t, "profile", n.About.Facets[0].Namespace)
		require.Equal(t, "avatar", n.About.Facets[0].Name)
	}
	first := ask(ids, 1, "").Data.Actors
	require.True(t, first.PageInfo.HasNextPage)
	rest := ask(ids, 2, first.PageInfo.EndCursor).Data.Actors
	require.False(t, rest.PageInfo.HasNextPage)
	require.Equal(t, result.Edges, append(first.Edges, rest.Edges...))
	onlyOrg := ask(ids, 20, "", "organization").Data.Actors.Edges
	require.Len(t, onlyOrg, 1)
	require.Equal(t, f.org, onlyOrg[0].Node.ID)
	require.Empty(t, ask([]uuid.UUID{hidden, unknown}, 20, "").Data.Actors.Edges)
	require.Empty(t, ask([]uuid.UUID{}, 20, "").Data.Actors.Edges)

	var batch []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,
 'batch-'||gen_random_uuid()||'@example.test','Batch','Author','Author '||i)->>'user_id')::uuid)
 FROM generate_series(1,150) i`).Scan(&batch))
	for _, size := range []int{0, len(batch)} {
		connection := ask(batch, size, "").Data.Actors
		require.Len(t, connection.Edges, len(batch))
		require.False(t, connection.PageInfo.HasNextPage)
		returned := make([]uuid.UUID, 0, len(batch))
		for _, edge := range connection.Edges {
			returned = append(returned, edge.Node.ID)
		}
		require.ElementsMatch(t, batch, returned)
	}
}

// Matrix's chat picker, verbatim (client-web src/main/crdPages/unifiedChat/ChatRecipientDirectory.v2.graphql, sha256
// 9d1983de43f568f39ee521205674e52b687a9fa257abc25a6e7a4325538f915e).
const chatRecipientDirectoryDocument = `query ChatRecipientDirectory($terms: String!) {
  actors(filter: { types: ["user"], terms: $terms }, first: 20) {
    edges {
      node {
        id
        about {
          displayName
          location
          facets { namespace name value }
        }
      }
    }
  }
}
`

// Query.actors' ordinary directory as matrix's chat picker reads it: READ_USERS on the platform,
// which every registered user holds (grant 194; legacy usersPaginated), lists users in creation order, a display-name
// substring when terms is given, minus the declared directory exclusions (a service profile: the bootstrap's
// spaces-reader), each face's location by its leaves' declared privileges; anonymous is refused.
func TestUserDirectoryOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	created := make([]uuid.UUID, 0, 3)
	for _, name := range []string{"Directory Alpha", "Directory Beta", "Directory Gamma"} {
		id, err := app.Creation{Repo: store}.CreateUser(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}),
			entity.PlatformID, core, app.NewUser{Email: uuid.NewString() + "@example.test", FirstName: "Directory", LastName: name,
				Profile: app.CreationProfile{Name: name}})
		require.NoError(t, err)
		created = append(created, id)
	}
	var service uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM "user" WHERE email='spaces-reader@alkem.io'`).Scan(&service))
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: &app.ActorDirectory{Repo: store, Reader: store}}}}), true, false)
	// City, country and geocoded coordinates are READ_META leaves. The address line needs READ_USER_SETTINGS.
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `UPDATE profile SET location='{"city":"Delft","country":"NL","lat":52.01,"lng":4.36,"addressLine1":"Hidden street 1"}' WHERE entity_id=$1`, created[0])
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	type answer struct {
		Data *struct {
			Actors struct {
				Edges []struct {
					Node struct {
						ID    uuid.UUID
						About struct {
							DisplayName string
							Location    map[string]any
						}
					}
				}
			}
		}
		Errors []struct {
			Extensions struct{ Code string }
		}
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	ask := func(actor app.ActorContext, terms string) answer {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": chatRecipientDirectoryDocument, "variables": map[string]any{"terms": terms}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result answer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	member := app.ActorContext{Requester: f.member, Effective: f.member}
	picked := ask(member, "directory")
	require.Empty(t, picked.Errors)
	ids := make([]uuid.UUID, 0, len(picked.Data.Actors.Edges))
	for _, edge := range picked.Data.Actors.Edges {
		ids = append(ids, edge.Node.ID)
	}
	require.Equal(t, created, ids, "creation order, the display-name substring")
	require.Equal(t, "Directory Alpha", picked.Data.Actors.Edges[0].Node.About.DisplayName)
	require.Equal(t, map[string]any{"city": "Delft", "country": "NL", "lat": 52.01, "lng": 4.36}, picked.Data.Actors.Edges[0].Node.About.Location,
		"the address line needs READ_USER_SETTINGS")
	require.Equal(t, 3, picked.Extensions.SQL, "the bound session, the listing and the faces")
	all := ask(member, "")
	require.Empty(t, all.Errors)
	everyone := make([]uuid.UUID, 0, len(all.Data.Actors.Edges))
	for _, edge := range all.Data.Actors.Edges {
		everyone = append(everyone, edge.Node.ID)
	}
	require.False(t, slices.Contains(everyone, service), "a service profile is excluded from the directory")
	refused := ask(app.ActorContext{Anonymous: true}, "directory")
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code, "anonymous holds no READ_USERS")
	// the keyset continues in creation order (the cursor the picker does not select yet)
	directory := &app.ActorDirectory{Repo: store, Reader: store}
	terms := "directory"
	first, err := directory.Actors(app.WithActor(t.Context(), member), nil, []string{"user"}, &terms, 2, nil, app.SpaceSelection{ActorFields: []string{"id"}})
	require.NoError(t, err)
	require.True(t, first.HasNext)
	require.Equal(t, created[:2], []uuid.UUID{first.Rows[0].ID, first.Rows[1].ID})
	after := first.Rows[1].String()
	next, err := directory.Actors(app.WithActor(t.Context(), member), nil, []string{"user"}, &terms, 2, &after, app.SpaceSelection{ActorFields: []string{"id"}})
	require.NoError(t, err)
	require.False(t, next.HasNext)
	require.Equal(t, created[2:], []uuid.UUID{next.Rows[0].ID})
}
