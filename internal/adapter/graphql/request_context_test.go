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
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type requestContextConfig struct {
	actor  app.ActorContext
	matrix app.ConfigMatrix
	calls  int
	err    error
}

func (c *requestContextConfig) Config(ctx context.Context) (*app.ConfigDocument, error) {
	c.actor = app.ActorFrom(ctx)
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return &app.ConfigDocument{PlatformID: uuid.New(), Matrix: c.matrix}, nil
}

func TestRequestContextSurvivesAdmittedGraphQLRefusals(t *testing.T) {
	t.Parallel()
	actorID := uuid.New()
	for _, tc := range []struct {
		name, query, code string
		failure           error
		status, calls     int
	}{
		{name: "preflight refusal", query: `{spaces(filter:{kind:SPACE,depths:[1],status:[ACTIVE]}){edges{node{id}}}}`, code: "UNAVAILABLE", status: http.StatusOK},
		{name: "executed resolver failure", query: `{config{platformId}}`, failure: domain.ErrUnavailable, code: "UNAVAILABLE", status: http.StatusOK, calls: 1},
		{name: "schema validation failure", query: `{notAQueryField}`, code: "VALIDATION", status: http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configuration := &requestContextConfig{err: tc.failure}
			handler := middleware.Auth(middleware.AuthConfig{
				Bearer: requestContextBearer{actor: actorID},
				Resolve: func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error) {
					return app.ActorContext{Requester: actorID, Effective: actorID}, nil
				},
			}, zap.NewNop(), requestContextServer(configuration))
			payload, err := json.Marshal(map[string]string{"query": tc.query})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer actual-verifier-witness")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var result struct {
				Data   any `json:"data"`
				Errors []struct {
					Extensions map[string]string `json:"extensions"`
				} `json:"errors"`
				Extensions struct {
					RequestContext struct {
						Requester uuid.UUID `json:"requester"`
						Effective uuid.UUID `json:"effective"`
						Anonymous bool      `json:"anonymous"`
					} `json:"requestContext"`
				} `json:"extensions"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Nil(t, result.Data)
			require.Len(t, result.Errors, 1)
			require.Equal(t, tc.code, result.Errors[0].Extensions["code"])
			require.Equal(t, actorID, result.Extensions.RequestContext.Requester)
			require.Equal(t, actorID, result.Extensions.RequestContext.Effective)
			require.False(t, result.Extensions.RequestContext.Anonymous)
			require.Equal(t, tc.calls, configuration.calls)
		})
	}
}

type requestContextBearer struct{ actor uuid.UUID }

func (b requestContextBearer) Verify(context.Context, string) (middleware.BearerIdentity, error) {
	return middleware.BearerIdentity{ActorID: b.actor}, nil
}

func requestContextServer(configuration *requestContextConfig) http.Handler {
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{
		Svc: &app.Services{Config: configuration},
	}, Directives: resolver.Directives()})
	return graphadapter.NewServer(executable, true, false)
}

func TestRequestContextUsesAdmissionForConfigOnlyOperations(t *testing.T) {
	t.Parallel()
	requester, effective, guest, forged := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	matrix := app.ConfigMatrix{
		HomeserverURL:  "https://matrix.example.test",
		ServerName:     "matrix.example.test",
		SessionBaseURL: "https://alkemio.example.test/api/matrix",
	}
	for _, tc := range []struct {
		name      string
		presented uuid.UUID
		admitted  uuid.UUID
		refusal   error
		status    int
	}{
		{name: "anonymous", status: http.StatusOK},
		{name: "member acting for subject", presented: requester, admitted: effective, status: http.StatusOK},
		{name: "real guest session actor", presented: guest, admitted: guest, status: http.StatusOK},
		{name: "refused identity", presented: requester, refusal: app.ErrUnauthenticated, status: http.StatusUnauthorized},
		{name: "admission unavailable", presented: requester, refusal: domain.ErrUnavailable, status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configuration := &requestContextConfig{matrix: matrix}
			admissions := 0
			handler := middleware.Auth(middleware.AuthConfig{
				Bearer: requestContextBearer{actor: tc.presented},
				Resolve: func(ctx context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
					admissions++
					require.Equal(t, tc.presented, id)
					actor := app.ActorFrom(ctx)
					actor.Effective = tc.admitted
					actor.VerifiedEmail = "not-a-response@example.test"
					return actor, tc.refusal
				},
			}, zap.NewNop(), requestContextServer(configuration))
			payload, err := json.Marshal(map[string]any{
				"query": `{config{matrix{homeserverUrl serverName sessionBaseUrl}}}`,
				"extensions": map[string]any{"requestContext": map[string]any{
					"requester": forged, "effective": forged, "anonymous": true,
				}},
			})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			if tc.presented != uuid.Nil {
				request.Header.Set("Authorization", "Bearer opaque-provider-token")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var result struct {
				Data struct {
					Config struct {
						Matrix app.ConfigMatrix `json:"matrix"`
					} `json:"config"`
				} `json:"data"`
				Errors     []json.RawMessage          `json:"errors"`
				Extensions map[string]json.RawMessage `json:"extensions"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			if tc.status != http.StatusOK {
				require.Zero(t, configuration.calls)
				require.NotContains(t, result.Extensions, "requestContext")
				require.Equal(t, 1, admissions)
				return
			}
			require.Empty(t, result.Errors, response.Body.String())
			require.Equal(t, matrix, result.Data.Config.Matrix)
			require.Equal(t, 1, configuration.calls)
			wantRequester, wantEffective, anonymous := tc.presented, tc.admitted, tc.presented == uuid.Nil
			if anonymous {
				wantRequester, wantEffective = entity.AnonymousActorID, entity.AnonymousActorID
				require.Zero(t, admissions)
			} else {
				require.Equal(t, 1, admissions, "response metadata must not perform another identity admission")
			}
			want, err := json.Marshal(map[string]any{"requester": wantRequester, "effective": wantEffective, "anonymous": anonymous})
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(result.Extensions["requestContext"]))
			require.Equal(t, configuration.actor.Requester, wantRequester)
			require.Equal(t, configuration.actor.Effective, wantEffective)
			require.NotContains(t, response.Body.String(), "opaque-provider-token")
			require.NotContains(t, response.Body.String(), "not-a-response@example.test")
			require.Contains(t, result.Extensions, "sqlQueries", "existing response extensions remain available")
		})
	}
}

func TestRequestContextDoesNotInventAdmissionForAnUnboundHandler(t *testing.T) {
	t.Parallel()
	configuration := &requestContextConfig{}
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{config{platformId}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	requestContextServer(configuration).ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, 1, configuration.calls)
	require.NotContains(t, response.Body.String(), `"requestContext"`)
}
