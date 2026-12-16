package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

const nativeRouteQuery = `query NativeRouteResolution($url: String!) {
  resolve(url: $url) {
    matchedPrefix
    remainder
    state
    node {
      id
      entityType
      __typename
      ... on Space { kind ...SpaceInputs }
      ... on Post { url contentKind parentPost { id } }
    }
    ancestors {
      id
      entityType
      __typename
      # a document's own post: the signing return lands on a document URL and reopens its post
      ... on Post { url contentKind parentPost { id } }
      ... on Space {
        kind
        depth
        url
        about {
          displayName
          tagline
          avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
          banner: facets(namespace: "profile", names: ["banner"]) { namespace name value }
          card: facets(namespace: "profile", names: ["card"]) { namespace name value }
        }
      }
    }
    closestReadable {
      id
      entityType
      __typename
      ... on Space { url }
    }
    space { id entityType kind ...SpaceInputs }
    homepage { id }
  }
}

fragment SpaceInputs on Space {
  depth
  url
  settings
  stages { id sortOrder }
}`

type routeResponseNode struct {
	ID         uuid.UUID
	EntityType string
	Kind       string
	Depth      int
	URL        *string
}
type routeResponse struct {
	Data *struct {
		Resolve *struct {
			State           string
			MatchedPrefix   *string
			Remainder       []string
			Node            *routeResponseNode
			Ancestors       []routeResponseNode
			ClosestReadable *routeResponseNode
			Space           *routeResponseNode
			Homepage        *routeResponseNode
		}
	}
	Errors []json.RawMessage
}

func requestRoute(t *testing.T, f *nodeAboutFixture, actor app.ActorContext, url string) routeResponse {
	t.Helper()
	f.trace.cause.Store(nil)
	before, keyed := f.trace.reads.Load(), f.trace.keyed.Load()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
	}))
	t.Cleanup(server.Close)
	body, err := json.Marshal(map[string]any{"query": nativeRouteQuery, "variables": map[string]any{"url": url}})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var result routeResponse
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	if cause := f.trace.cause.Load(); cause != nil {
		t.Logf("restricted Resolve SQL cause: state=%s schema=%s table=%s column=%s message=%s where=%s", cause.Code, cause.SchemaName, cause.TableName, cause.ColumnName, cause.Message, cause.Where)
	}
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, int64(1), f.trace.reads.Load()-before, "one face read for the complete route document")
	require.Equal(t, int64(1), f.trace.keyed.Load()-keyed, "the shipped route uses the narrow statement")
	require.Zero(t, f.trace.oldReads.Load(), "no old route lookup")
	return result
}

func TestResolveRestrictedRuntimeActualSpaceFaces(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, false)
	tx, err := f.owner.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	var member, private uuid.UUID
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT (create_user_graph(NULL,$1,'Route','Member','Ordinary route member')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&member))
	privateHandle := "route-private-" + uuid.NewString()
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Actual private route',
  '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
  (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, privateHandle, f.actor.Effective).Scan(&private))
	_, err = tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, member, private)
	require.NoError(t, err)
	var roles []string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT array_agg(role::text ORDER BY role::text) FROM credential WHERE actor_id=$1 AND resource_id=$2`, member, private).Scan(&roles))
	require.Equal(t, []string{"member"}, roles)
	require.NoError(t, tx.Commit(t.Context()))
	for _, test := range []struct {
		name, path, state string
		actor             app.ActorContext
		id                uuid.UUID
	}{
		{"public visitor", "/" + f.rootHandle, "OK", app.ActorContext{Anonymous: true}, f.root},
		{"public route suffix", "/" + f.rootHandle + "/about", "OK", app.ActorContext{Anonymous: true}, f.root},
		{"private visitor", "/" + privateHandle, "FORBIDDEN", app.ActorContext{Anonymous: true}, private},
		{"private member", "/" + privateHandle, "OK", app.ActorContext{Requester: member, Effective: member}, private},
		{"unknown", "/unknown-" + uuid.NewString(), "NOT_FOUND", app.ActorContext{Anonymous: true}, uuid.Nil},
		{"unknown typed child", "/" + f.rootHandle + "/challenges/unknown-child", "NOT_FOUND", app.ActorContext{Anonymous: true}, uuid.Nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := requestRoute(t, f, test.actor, test.path)
			require.Empty(t, result.Errors, "the complete legitimate route operation must never fail INTERNAL or unsupported")
			require.Nil(t, f.trace.cause.Load())
			require.NotNil(t, result.Data)
			require.NotNil(t, result.Data.Resolve)
			route := result.Data.Resolve
			require.Equal(t, test.state, route.State)
			if test.name == "public route suffix" {
				require.Equal(t, []string{"about"}, route.Remainder)
			} else {
				require.Empty(t, route.Remainder)
			}
			require.Empty(t, route.Ancestors)
			require.Nil(t, route.Homepage)
			if test.id == uuid.Nil {
				require.Nil(t, route.Node)
				require.Nil(t, route.Space)
				require.Nil(t, route.ClosestReadable)
				require.Nil(t, route.MatchedPrefix)
				return
			}
			require.NotNil(t, route.Node)
			require.Equal(t, test.id, route.Node.ID)
			require.Equal(t, "space", route.Node.EntityType)
			expectedPath := test.path
			if test.name == "public route suffix" {
				expectedPath = "/" + f.rootHandle
			}
			require.Equal(t, &expectedPath, route.MatchedPrefix)
			require.NotNil(t, route.Space)
			require.Equal(t, test.id, route.Space.ID)
			if test.state == "FORBIDDEN" {
				require.Nil(t, route.ClosestReadable)
			} else {
				require.NotNil(t, route.ClosestReadable)
				require.Equal(t, test.id, route.ClosestReadable.ID)
				require.Equal(t, &expectedPath, route.ClosestReadable.URL)
			}
		})
	}
}

func TestResolveRestrictedRuntimeAncestorFieldMask(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	tx, err := f.owner.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=ARRAY(
 SELECT ROW(r.field,CASE WHEN r.field='ancestors' THEN 'READ'::authz_privilege ELSE r.privilege END)::authz_read_field_privilege
 FROM unnest(read_field_privileges) r) WHERE entity_type='space'`)
	require.NoError(t, err)
	var handle string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.privateRoot).Scan(&handle))
	require.NoError(t, tx.Commit(t.Context()))
	result := requestRoute(t, f, app.ActorContext{Anonymous: true}, "/"+handle)
	require.Nil(t, f.trace.cause.Load())
	require.Nil(t, result.Data)
	require.Len(t, result.Errors, 1)
	var failure struct{ Extensions struct{ Code string } }
	require.NoError(t, json.Unmarshal(result.Errors[0], &failure))
	require.Equal(t, "FORBIDDEN", failure.Extensions.Code, "a masked nonnull list must never become an authorized empty spine")
}

// TestResolveRestrictedRuntimePostRouteAnswersItsContainingSpace resolves a post URL with the client's exact route document
// (NativeRouteResolution): a readable post answers itself as the node and its containing space as resolve.space, served as a
// Space (kind, depth), so the post detail opens on the space pages; a post in a space the visitor cannot read stays hidden.
func TestResolveRestrictedRuntimePostRouteAnswersItsContainingSpace(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	tx, err := f.owner.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	var privateHandle string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.privateRoot).Scan(&privateHandle))
	posts := map[uuid.UUID]uuid.UUID{}
	for _, space := range []uuid.UUID{f.root, f.privateRoot} {
		var post uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO post(id,content_kind)
		 SELECT create_entity_with_profile('post',$1,'route-post','Route post',NULL,NULL,$2),'text' RETURNING id`, space, f.actor.Effective).Scan(&post))
		posts[space] = post
	}
	require.NoError(t, tx.Commit(t.Context()))

	result := requestRoute(t, f, app.ActorContext{Anonymous: true}, "/"+f.rootHandle+"/collaboration/route-post")
	require.Empty(t, result.Errors)
	route := result.Data.Resolve
	require.Equal(t, "OK", route.State)
	require.NotNil(t, route.Node)
	require.Equal(t, posts[f.root], route.Node.ID)
	require.Equal(t, "post", route.Node.EntityType)
	require.NotNil(t, route.Space, "a readable post answers its containing space")
	require.Equal(t, f.root, route.Space.ID)
	require.Equal(t, "space", route.Space.EntityType)
	require.Zero(t, route.Space.Depth)
	require.NotEmpty(t, route.Space.Kind)
	require.Len(t, route.Ancestors, 1)
	require.Equal(t, f.root, route.Ancestors[0].ID)

	hidden := requestRoute(t, f, app.ActorContext{Anonymous: true}, "/"+privateHandle+"/collaboration/route-post")
	require.Empty(t, hidden.Errors)
	require.Equal(t, "NOT_FOUND", hidden.Data.Resolve.State, "a post the visitor cannot read stays hidden")
	require.Nil(t, hidden.Data.Resolve.Node)
	require.Nil(t, hidden.Data.Resolve.Space)
}
