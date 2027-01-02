package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/executor"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestExplorerHTTPWholeOperationRefusal(t *testing.T) {
	t.Parallel()
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	server := graphadapter.NewServer(executable, false, false)
	actor := uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	for _, tc := range []struct {
		query, code string
	}{
		{`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]}){edges{node{id}}} later:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},after:"invalid"){edges{node{id}}}}`, "VALIDATION"},
		{`{config{links{key url}} spaces(filter:{kind:SPACE,depths:[1],status:[ACTIVE]}){edges{node{id}}}}`, "UNAVAILABLE"}, // an unserved filter shape
	} {
		payload, err := json.Marshal(map[string]string{"query": tc.query})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result struct {
			Data   any `json:"data"`
			Errors []struct {
				Extensions map[string]string `json:"extensions"`
			} `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Len(t, result.Errors, 1, response.Body.String())
		require.Equal(t, tc.code, result.Errors[0].Extensions["code"], response.Body.String())
		require.Nil(t, result.Data)
	}
}

type mountedReadRepository struct {
	actor uuid.UUID
	ids   []uuid.UUID
	calls int
}

func (r *mountedReadRepository) HubHostID(context.Context, string) (*uuid.UUID, error) {
	return nil, nil
}

func (r *mountedReadRepository) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *mountedReadRepository) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*app.SubtreeListing, error) {
	r.actor, r.ids = app.ActorFrom(ctx).Effective, []uuid.UUID{query.Root}
	r.calls++
	return nil, domain.ErrForbidden
}

func TestDesignedNodeRootHTTPReachesReaderAndPreservesRefusal(t *testing.T) {
	t.Parallel()
	actor, target := uuid.New(), uuid.New()
	repository := &mountedReadRepository{}
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers:  &resolver.Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: &app.SubtreeService{Repository: repository}}}},
		Directives: resolver.Directives(),
	})
	server := graphadapter.NewServer(executable, false, false)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	payload, err := json.Marshal(map[string]string{"query": `{selected:node(id:"` + target.String() + `"){id ... on Space{about{displayName}}}}`})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, 1, repository.calls)
	require.Equal(t, actor, repository.actor)
	require.Equal(t, []uuid.UUID{target}, repository.ids)
	var result struct {
		Errors []struct {
			Path       []string          `json:"path"`
			Extensions map[string]string `json:"extensions"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Len(t, result.Errors, 1, response.Body.String())
	require.Equal(t, []string{"selected"}, result.Errors[0].Path)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
}

// The public configuration is read-only, so its five documents share one database.
func TestPublicConfigOverHTTP(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	t.Run("registration legal links do not load unserved services", func(t *testing.T) { publicConfigLegalLinks(t, pool) })
	t.Run("assistant choices", func(t *testing.T) { publicConfigAssistantChoices(t, pool) })
	t.Run("declared AI engines", func(t *testing.T) { publicConfigAIEngines(t, pool) })
	t.Run("notification catalogue", func(t *testing.T) { publicConfigNotificationCatalogue(t, pool) })
	t.Run("deferred fields", func(t *testing.T) { publicConfigDeferredFields(t, pool) })
}

// An object builds its @defer group only for a deferred field. Each deferred field still arrives in its own payload
// under its label and object path, and an invalid non-null field nulls that label's payload.
func publicConfigDeferredFields(t *testing.T, pool *pgxpool.Pool) {
	configuration, err := app.NewPublicConfig(t.Context(), postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), configTestOptions())
	require.NoError(t, err)
	exec := executor.New(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{Config: configuration}}, Directives: resolver.Directives()}))
	run := func(query string) []*graphql.Response {
		ctx := graphql.StartOperationTrace(t.Context())
		operation, errs := exec.CreateOperationContext(ctx, &graphql.RawParams{Query: query})
		require.Empty(t, errs)
		next, ctx := exec.DispatchOperation(ctx, operation)
		var responses []*graphql.Response
		for response := next(ctx); response != nil; response = next(ctx) {
			responses = append(responses, response)
		}
		return responses
	}
	type kinds struct {
		Config struct {
			NotificationKinds []struct{ Type, Timing json.RawMessage }
		}
	}
	decode := func(response *graphql.Response) kinds {
		var data kinds
		require.NoError(t, json.Unmarshal(response.Data, &data))
		return data
	}
	plain := run(`{config{notificationKinds{type timing:debounce(channel:"email"){quiet max}}}}`)
	require.Len(t, plain, 1)
	require.Nil(t, plain[0].HasNext)
	whole := decode(plain[0]).Config.NotificationKinds
	require.Len(t, whole, 52)

	deferred := run(`{config{notificationKinds{type ... @defer(label:"timing"){timing:debounce(channel:"email"){quiet max}}}}}`)
	require.Len(t, deferred, 1+len(whole))
	require.True(t, *deferred[0].HasNext)
	initial := decode(deferred[0]).Config.NotificationKinds
	require.Len(t, initial, len(whole), "the initial response keeps every kind's type")
	for i, kind := range initial {
		require.JSONEq(t, string(whole[i].Type), string(kind.Type))
		require.Equal(t, "null", string(kind.Timing))
	}
	// each payload names one kind's object path, every kind exactly once
	pathIndex := func(payload *graphql.Response, seen map[int]bool) int {
		require.Len(t, payload.Path, 3)
		require.Equal(t, ast.Path{ast.PathName("config"), ast.PathName("notificationKinds")}, payload.Path[:2])
		index := int(payload.Path[2].(ast.PathIndex))
		require.Less(t, index, len(whole))
		require.False(t, seen[index])
		seen[index] = true
		return index
	}
	seen := map[int]bool{}
	for i, payload := range deferred[1:] {
		require.Equal(t, "timing", payload.Label)
		index := pathIndex(payload, seen)
		require.JSONEq(t, `{"timing":`+string(whole[index].Timing)+`}`, string(payload.Data))
		require.Empty(t, payload.Errors)
		require.Equal(t, i < len(whole)-1, *payload.HasNext)
	}

	invalid := run(`{config{notificationKinds{type ... @defer(label:"bad"){debounce(channel:"sms"){quiet}}}}}`)
	require.Len(t, invalid, 1+len(whole))
	failed := map[int]bool{}
	for _, payload := range invalid[1:] {
		require.Equal(t, "bad", payload.Label)
		pathIndex(payload, failed)
		require.Equal(t, "null", string(payload.Data))
		require.NotEmpty(t, payload.Errors)
	}
}

func publicConfigLegalLinks(t *testing.T, pool *pgxpool.Pool) {
	configuration, err := app.NewPublicConfig(t.Context(), postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), configTestOptions())
	require.NoError(t, err)
	services := &app.Services{Config: configuration}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()})
	server := graphadapter.NewServer(executable, false, false)
	payload := []byte(`{"query":"{legal:config{items:links{name:key href:url}}}"}`)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"data":{"legal":{"items":[{"name":"terms","href":"https://example.test/terms"},{"name":"privacy","href":"https://example.test/privacy"},{"name":"support","href":"https://example.test/support"},{"name":"documentation","href":"https://example.test/docs"},{"name":"domain","href":"https://example.test"}]}}}`, response.Body.String())
}

func publicConfigAssistantChoices(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	configuration, err := app.NewPublicConfig(ctx, postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), configTestOptions())
	require.NoError(t, err)
	services := &app.Services{Config: configuration}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()})
	server := graphadapter.NewServer(executable, false, false)
	payload := []byte(`{"query":"{config{assistantCapabilities{name displayName description kind}}}"}`)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var rows []app.ConfigCapability
	raw, err := pool.Query(ctx, `SELECT c.value,c.settings->>'display_name',c.description,c.settings->>'kind'
 FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL
 ORDER BY s.name,s.id,c.sort_order,c.id`)
	require.NoError(t, err)
	defer raw.Close()
	for raw.Next() {
		var row app.ConfigCapability
		require.NoError(t, raw.Scan(&row.Name, &row.DisplayName, &row.Description, &row.Kind))
		rows = append(rows, row)
	}
	require.NoError(t, raw.Err())
	require.Len(t, rows, 11)
	expected, err := json.Marshal(rows)
	require.NoError(t, err)
	require.JSONEq(t, `{"data":{"config":{"assistantCapabilities":`+string(expected)+`}}}`, response.Body.String())
}

func publicConfigAIEngines(t *testing.T, pool *pgxpool.Pool) {
	configuration, err := app.NewPublicConfig(t.Context(), postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), configTestOptions())
	require.NoError(t, err)
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Config: configuration}}, Directives: resolver.Directives(),
	})
	server := graphadapter.NewServer(executable, false, false)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{config{aiEngines{name displayName enabled hostingLocation capabilities}}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Errors []json.RawMessage
		Data   struct{ Config app.ConfigDocument }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors)
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM ai_engine").Scan(&count))
	require.Len(t, result.Data.Config.AIEngines, count)
	require.Greater(t, count, 0)
	for _, engine := range result.Data.Config.AIEngines {
		if engine.Name == "expert" {
			require.True(t, engine.Enabled)
			require.NotEmpty(t, engine.DisplayName)
			require.NotNil(t, engine.HostingLocation)
			var capabilities struct{ Ingest bool }
			require.NoError(t, json.Unmarshal(engine.Capabilities, &capabilities))
			require.True(t, capabilities.Ingest)
			return
		}
	}
	t.Fatal("the declared expert engine is missing")
}
