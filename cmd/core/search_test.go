package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v9"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSearchFoundationOverHTTP(t *testing.T) {
	// Serial: writes to the shard's Elasticsearch.
	ctx := t.Context()
	poolConfig := testkit.RegistryDatabase(t).Config()
	faults := &fileFaults{}
	poolConfig.ConnConfig.Tracer = faults
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	logger := zaptest.NewLogger(t)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	prefix := "search-core-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg := &config.Config{Search: &config.Search{URL: endpoint}}
	cfg.Bootstrap.DefaultFlowStates = []string{"Backlog", "Done"}
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	configureCoreNotificationFixture(t, cfg, "")
	off := *cfg
	off.Search = nil
	disabled, err := buildSpacesServices(ctx, pool, store, &off, logger)
	require.NoError(t, err)
	require.Nil(t, disabled.Search.Index, "without a URL the root has no index")
	require.Nil(t, disabled.outbox.search, "and nothing indexes")
	require.False(t, disabled.Ops.SearchEnabled)
	declarations := "SearchCategoryRows"
	faults.fail.Store(&declarations)
	_, err = buildSpacesServices(ctx, pool, store, cfg, logger)
	faults.fail.Store(nil)
	require.ErrorContains(t, err, "search declarations", "core does not start without the search declarations")
	_, err = buildSpacesServices(ctx, pool, store, cfg, logger)
	require.ErrorContains(t, err, "COLLAB_EDIT_URL and FILE_INTERNAL_URL")
	cfg.DocumentOpen.CollabEditURL = "http://collaboration.test"
	cfg.DocumentOpen.FileInternalURL = "http://file.test"
	services, err := buildSpacesServices(ctx, pool, store, cfg, logger)
	require.NoError(t, err)
	require.NotNil(t, services.outbox.search)
	require.True(t, services.Ops.SearchEnabled)
	require.NoError(t, services.bootstrap(ctx, store, cfg, logger))
	system := app.WithActor(ctx, app.ActorContext{Requester: services.CoreServiceActor, Effective: services.CoreServiceActor})

	var parent uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='space' AND handle='eco1'`).Scan(&parent))
	_, err = pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar WHERE entity_id=$1 AND fact_id='allow_subspaces'`, parent)
	require.NoError(t, err)
	newUser := func(name string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Search',$2,$2)->>'user_id')::uuid`, name+"@example.test", name).Scan(&id))
		return id
	}
	creator, outsider := newUser("search-member"), newUser("search-outsider")
	require.NoError(t, services.SpaceCreate.AssignRole(system, services.CoreServiceActor, creator, parent, "member"))
	_, err = pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 VALUES($1,'space','parent_rights_policy',ROW('string',NULL,NULL,'inherit')::authz_scalar)
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, parent)
	require.NoError(t, err)
	var privateRoot uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'search-private-parent','Private search parent',
	 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
	 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, creator).Scan(&privateRoot))

	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services.Services}, Directives: resolver.Directives(),
	}), true, false)
	type searchReply struct {
		Data       json.RawMessage
		Extensions struct{ SQLQueries int }
		Errors     []struct{ Extensions map[string]any }
	}
	call := func(ctx context.Context, actor uuid.UUID, query string, vars map[string]any) searchReply {
		body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
		require.NoError(t, err)
		ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == uuid.Nil})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		var result searchReply
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &result))
		return result
	}
	token := "search" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const document = `query($input:SearchInput!){search(input:$input){category total cursor hits{score matched node{... on Space{id depth}} space{id}}}}`
	type bucket struct {
		Category string
		Total    *int
		Cursor   *string
		Hits     []struct {
			Matched []string
			Node    struct{ ID uuid.UUID }
			Space   struct{ ID uuid.UUID }
		}
	}
	open := func(ctx context.Context, actor uuid.UUID, params map[string]any) (bucket, searchReply) {
		reply := call(ctx, actor, document, map[string]any{"input": params})
		var page struct{ Search []bucket }
		require.NoError(t, json.Unmarshal(reply.Data, &page))
		if len(page.Search) == 1 {
			return page.Search[0], reply
		}
		return bucket{}, reply
	}
	const create = `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`
	createChild := func(parent uuid.UUID, suffix string) uuid.UUID {
		blueprint, err := json.Marshal(map[string]any{"v": 1, "root": "s", "nodes": []any{
			map[string]any{"key": "s", "parent": nil, "type": "space", "profile": map[string]string{"display_name": token + " " + suffix}},
		}})
		require.NoError(t, err)
		response := call(ctx, creator, create, map[string]any{"input": map[string]any{"parent": parent, "blueprint": json.RawMessage(blueprint)}})
		require.Empty(t, response.Errors)
		var result struct {
			CreateSpace struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(response.Data, &result))
		require.NotEqual(t, uuid.Nil, result.CreateSpace.Node.ID)
		return result.CreateSpace.Node.ID
	}
	first, second, hidden := createChild(parent, "first"), createChild(parent, "second"), createChild(privateRoot, "private")
	audience := func(target uuid.UUID, mode string) {
		response := call(ctx, creator, `mutation($id:UUID!,$audience:Audience!){setSpaceAudience(id:$id,audience:$audience){id}}`,
			map[string]any{"id": target, "audience": mode})
		require.Empty(t, response.Errors)
	}
	audience(first, "PUBLIC")
	audience(second, "PUBLIC")
	audience(hidden, "RESTRICTED")
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member') ON CONFLICT DO NOTHING`, creator, hidden)
	require.NoError(t, err)
	index := newSearchIndex(t, endpoint, prefix)
	services.Search.Index = index.Index
	index.put(t, index.entry(t, system, store, parent, token, "space", ""), index.entry(t, system, store, first, token, "space", ""),
		index.entry(t, system, store, second, token, "space", ""), index.entry(t, system, store, hidden, token, "space", ""))
	params := map[string]any{"terms": []string{token}, "types": []string{"SUBSPACE"}, "size": 1, "categories": []string{"SPACES"}}
	page, response := open(ctx, outsider, params)
	require.Empty(t, response.Errors)
	require.Equal(t, new(2), page.Total)
	require.NotNil(t, page.Cursor)
	require.Len(t, page.Hits, 1)
	require.Contains(t, page.Hits[0].Matched, token)
	require.Equal(t, parent, page.Hits[0].Space.ID)
	before := page.Hits[0].Node.ID
	params["cursors"] = map[string]string{"SPACES": *page.Cursor}
	next, response := open(ctx, outsider, params)
	require.Empty(t, response.Errors)
	require.Equal(t, new(2), next.Total)
	require.Nil(t, next.Cursor)
	require.Len(t, next.Hits, 1)
	require.ElementsMatch(t, []uuid.UUID{first, second}, []uuid.UUID{before, next.Hits[0].Node.ID})
	params["types"] = []string{"SPACE"}
	_, response = open(ctx, outsider, params)
	require.Equal(t, "VALIDATION", response.Errors[0].Extensions["code"])
	delete(params, "cursors")
	params["types"] = []string{"SUBSPACE"}
	mine, reply := open(ctx, creator, params)
	require.Empty(t, reply.Errors)
	require.Equal(t, new(3), mine.Total)
	anon, reply := open(ctx, uuid.Nil, params)
	require.Empty(t, reply.Errors)
	require.Equal(t, new(2), anon.Total)
	params["scope"] = parent
	scoped, reply := open(ctx, outsider, params)
	require.Empty(t, reply.Errors)
	require.Len(t, scoped.Hits, 1)
	require.Equal(t, 2, *scoped.Total, "a scoped search counts what the caller may read under the scope, beyond the page")
	delete(params, "scope")
	params["categories"] = []string{"ACTORS"}
	refused := call(ctx, outsider, document, map[string]any{"input": params})
	require.Equal(t, "VALIDATION", refused.Errors[0].Extensions["code"], "a category that is not seeded")
	params["categories"] = []string{"SPACES"}
	above := call(ctx, outsider, document, map[string]any{"input": map[string]any{"terms": []string{token}, "size": 5000}})
	require.Empty(t, above.Errors, "a size above the bucket maximum is served, never refused (#237 A-L25)")
	for _, invalid := range []map[string]any{
		{"terms": []string{token}, "size": 0},
		{"terms": []string{" "}},
		{"terms": []string{token}, "cursors": "invalid"},
		{"terms": []string{token}, "cursors": map[string]int{"SPACES": 1}},
		{"terms": []string{token}, "cursors": map[string]string{"ACTORS": "x"}},
		{"terms": []string{token}, "cursors": map[string]string{"SPACES": "invalid"}},
	} {
		response := call(ctx, outsider, document, map[string]any{"input": invalid})
		require.Len(t, response.Errors, 1)
		require.Equal(t, "VALIDATION", response.Errors[0].Extensions["code"])
	}

	params["types"] = []string{"SPACE"}
	roots, rootResponse := open(ctx, outsider, params)
	require.Empty(t, rootResponse.Errors)
	require.Equal(t, new(1), roots.Total)
	require.Len(t, roots.Hits, 1)
	require.Equal(t, parent, roots.Hits[0].Node.ID)
	params["types"] = []string{"SUBSPACE"}

	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		_, reply := open(ctx, outsider, params)
		require.Empty(t, reply.Errors)
		samples = append(samples, testkit.BudgetSample{SQLQueries: reply.Extensions.SQLQueries, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, document, "SPACES count and keyset page", samples)
}

// searchIndex is a disposable index of this test alone, written through the adapter as the push side writes it.
type searchIndex struct {
	*searchadapter.Index
	raw      func(ctx context.Context, method, route string)
	rawIndex func(ctx context.Context, method, name, route string)
}

func newSearchIndex(t *testing.T, endpoint, prefix string) *searchIndex {
	t.Helper()
	index, err := searchadapter.New(searchadapter.Config{URL: endpoint, Prefix: prefix})
	require.NoError(t, err)
	require.NoError(t, index.Ensure(t.Context()))
	require.NoError(t, index.EnsureReadAlias(t.Context()))
	client, err := elasticsearch.New(elasticsearch.WithAddresses(endpoint))
	require.NoError(t, err)
	rawIndex := func(ctx context.Context, method, name, route string) {
		req, err := http.NewRequestWithContext(ctx, method, "/"+name+route, http.NoBody)
		require.NoError(t, err)
		response, err := client.Perform(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
		require.Less(t, response.StatusCode, 300)
	}
	raw := func(ctx context.Context, method, route string) { rawIndex(ctx, method, index.Name(), route) }
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		raw(ctx, http.MethodDelete, "")
	})
	return &searchIndex{Index: index, raw: raw, rawIndex: rawIndex}
}

// entry is an entity's document as the push side builds it, its ancestors and depth read from the database.
func (s *searchIndex) entry(t *testing.T, ctx context.Context, store *postgres.Store, id uuid.UUID, name, kind, position string) searchadapter.Document {
	t.Helper()
	rows, err := store.SearchEntities(ctx, []uuid.UUID{id})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	doc := searchadapter.Document{ID: id, EntityType: rows[0].Type, Kind: kind, Position: position, DisplayName: name, StageID: rows[0].Stage}
	depth := 0
	for _, a := range rows[0].Ancestors {
		doc.Ancestors = append(doc.Ancestors, a.ID)
		if a.Type == "space" {
			depth++
		}
		if a.Stage != nil {
			doc.StageID = a.Stage
		}
	}
	if doc.EntityType == "space" {
		doc.Depth = &depth
	}
	return doc
}

func (s *searchIndex) put(t *testing.T, docs ...searchadapter.Document) {
	t.Helper()
	actions := make([]searchadapter.Action, len(docs))
	for i := range docs {
		actions[i] = searchadapter.Action{ID: docs[i].ID, Document: &docs[i]}
	}
	rejected, err := s.Bulk(t.Context(), actions)
	require.NoError(t, err)
	require.Empty(t, rejected)
	s.raw(t.Context(), http.MethodPost, "/_refresh")
}
