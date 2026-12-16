package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestErrorPresenterSeparatesClientMessagesFromDiagnostics(t *testing.T) {
	t.Parallel()
	pgerr := &pgconn.PgError{Code: "AKX06", Message: "private diagnostic"}
	for _, tc := range []struct {
		name, code, message string
		err                 error
	}{
		{"not found", "NOT_FOUND", "not found", errors.Join(domain.ErrNotFound, pgerr)},
		{"forbidden", "FORBIDDEN", "forbidden", errors.Join(domain.ErrForbidden, pgerr)},
		{"conflict", "CONFLICT", "conflict", errors.Join(domain.ErrConflict, pgerr)},
		{"unavailable", "UNAVAILABLE", "unavailable", errors.Join(domain.ErrUnavailable, pgerr)},
		{"invalid", "VALIDATION", "invalid", errors.Join(domain.ErrInvalid, pgerr)},
		{"bare validation", "VALIDATION", "invalid", errors.Join(app.ErrValidation, pgerr)},
		{"authored validation", "VALIDATION", "choose a choice set", fmt.Errorf("service context: %w", &app.ValidationError{Message: "choose a choice set", Cause: pgerr})},
		{"refresh source required", "KNOWLEDGE_REFRESH_SOURCE_REQUIRED", "Select a source.", fmt.Errorf("service context: %w", &app.ValidationError{Code: "KNOWLEDGE_REFRESH_SOURCE_REQUIRED", Message: "Select a source.", Cause: pgerr})},
		{"unsupported", "UNSUPPORTED_NODE_TYPE", "unsupported node type", errors.Join(app.ErrUnsupportedNodeType, pgerr)},
		{"visit budget", "VISIT_BUDGET_EXHAUSTED", "subtree visit budget exhausted", fmt.Errorf("subtree page: %w", app.ErrVisitBudget)},
		{"unknown", "INTERNAL", "internal error", fmt.Errorf("database query: %w", pgerr)},
		{"server policy", "INTERNAL", "internal error", fmt.Errorf("SQL model invariant violated: %w", &pgconn.PgError{Code: "AKD04", Message: "private policy diagnostic"})},
		{"model fact", "INTERNAL", "internal error", fmt.Errorf("SQL model invariant violated: %w", &pgconn.PgError{Code: "AKV04", Message: "private fact diagnostic"})},
		{"graphql error", "INTERNAL", "internal error", &gqlerror.Error{Message: pgerr.Error(), Path: ast.Path{ast.PathName("node")}, Extensions: map[string]any{"diagnostic": pgerr.Error()}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, observed := observer.New(zap.DebugLevel)
			requestID := uuid.New()
			ctx := app.WithRequestLogger(context.Background(), zap.New(core).With(zap.Stringer("requestID", requestID)))
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Field: graphql.CollectedField{Field: &ast.Field{Name: "node", Alias: "node"}}})
			presented := adapter.ErrorPresenter(ctx, tc.err)
			require.Equal(t, tc.message, presented.Message)
			require.Equal(t, tc.code, presented.Extensions["code"])
			errorID, ok := presented.Extensions["errorId"].(uuid.UUID)
			require.True(t, ok)
			require.NotEqual(t, uuid.Nil, errorID)
			require.NotContains(t, presented.Message, "SQLSTATE")
			require.NotContains(t, presented.Message, "ERROR:")
			require.Equal(t, ast.Path{ast.PathName("node")}, presented.Path)
			entry := observed.All()[0]
			var pgcause *pgconn.PgError
			var diagnostic string
			if errors.As(tc.err, &pgcause) {
				diagnostic = "PostgreSQL SQLSTATE " + pgcause.Code
			}
			require.Equal(t, diagnostic, entry.ContextMap()["error"])
			require.Equal(t, errorID.String(), entry.ContextMap()["errorId"])
			require.Equal(t, tc.code, entry.ContextMap()["code"])
			loggedID, err := uuid.Parse(entry.ContextMap()["requestID"].(string))
			require.NoError(t, err)
			require.Equal(t, requestID, loggedID)
			require.Equal(t, zap.ErrorLevel, entry.Level)
		})
	}
}

func TestPDFSigningRefusalsHaveActionableGraphQLErrors(t *testing.T) {
	certified := adapter.ErrorPresenter(t.Context(), app.PDFCertifiedNoChanges)
	require.Equal(t, "VALIDATION", certified.Extensions["code"])
	require.Equal(t, map[string]string{"code": "PDF_CERTIFIED_NO_CHANGES"}, certified.Extensions["details"])
	require.Equal(t, "This PDF is certified to disallow changes and cannot be signed.", certified.Message)

	signed := adapter.ErrorPresenter(t.Context(), app.PDFCosigningNotAvailable)
	require.Equal(t, "PDF_COSIGNING_NOT_AVAILABLE", signed.Extensions["code"])
	require.Equal(t, "Co-signing an already signed document is not available yet.", signed.Message)
}

// A removed read path answers its designed code and logs the marker and its site with the failure reference.
func TestErrorPresenterMarksARemovedReadPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code    string
		refusal error
	}{{"UNAVAILABLE", domain.ErrUnavailable}, {"UNSUPPORTED_NODE_TYPE", app.ErrUnsupportedNodeType}} {
		t.Run(tc.code, func(t *testing.T) {
			core, observed := observer.New(zap.DebugLevel)
			requestID := uuid.New()
			ctx := app.WithRequestLogger(context.Background(), zap.New(core).With(zap.Stringer("requestID", requestID)))
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Field: graphql.CollectedField{Field: &ast.Field{Name: "node", Alias: "node"}}})
			presented := adapter.ErrorPresenter(ctx, fmt.Errorf("node: %w", &app.RemovedReadPathError{Site: "reader-1", Refusal: tc.refusal}))
			require.Equal(t, tc.code, presented.Extensions["code"])
			errorID, ok := presented.Extensions["errorId"].(uuid.UUID)
			require.True(t, ok)
			require.NotEqual(t, uuid.Nil, errorID)
			require.NotContains(t, presented.Message, "reader-1")
			entry := observed.All()[0]
			require.Equal(t, zap.ErrorLevel, entry.Level)
			require.Equal(t, "placeholder hit", entry.Message)
			require.Equal(t, "placeholder", entry.ContextMap()["marker"])
			require.Equal(t, "reader-1", entry.ContextMap()["site"])
			require.Equal(t, tc.code, entry.ContextMap()["code"])
			require.Equal(t, requestID.String(), entry.ContextMap()["requestID"])
			require.NotContains(t, entry.ContextMap(), "path")
			require.Equal(t, errorID.String(), entry.ContextMap()["errorId"])
		})
	}
}

type presentedResponse struct {
	Data   map[string]any `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code    string    `json:"code"`
			ErrorID uuid.UUID `json:"errorId"`
		} `json:"extensions"`
	} `json:"errors"`
}

func presenterRequest(t *testing.T, server *httptest.Server, query string) (presentedResponse, uuid.UUID) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"query": query})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var result presentedResponse
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.NotEmpty(t, result.Errors)
	require.Equal(t, result.Errors[0].Extensions.ErrorID.String(), response.Header.Get("X-Error-ID"))
	requestID, err := uuid.Parse(response.Header.Get("X-Request-Id"))
	require.NoError(t, err)
	return result, requestID
}

func TestErrorPresenterHidesRealPostgresFailuresThroughResolvers(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE profile RENAME TO unavailable_profile`)
	require.NoError(t, err)
	core, observed := observer.New(zap.DebugLevel)
	server := httptest.NewServer(middleware.RequestID(zap.New(core), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), f.actor)))
	})))
	t.Cleanup(server.Close)
	result, requestID := presenterRequest(t, server, `{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{id about{displayName}}}}}`)
	require.Nil(t, result.Data)
	require.Len(t, result.Errors, 1)
	require.Equal(t, "internal error", result.Errors[0].Message)
	require.Equal(t, "INTERNAL", result.Errors[0].Extensions.Code)
	require.NotContains(t, result.Errors[0].Message, "SQLSTATE")
	entries := observed.FilterMessage("graphql request failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "PostgreSQL SQLSTATE 42P01", entries[0].ContextMap()["error"])
	require.Equal(t, result.Errors[0].Extensions.ErrorID.String(), entries[0].ContextMap()["errorId"])
	require.Equal(t, "INTERNAL", entries[0].ContextMap()["code"])
	require.Equal(t, "42P01", entries[0].ContextMap()["sqlstate"])
	loggedID, err := uuid.Parse(entries[0].ContextMap()["requestId"].(string))
	require.NoError(t, err)
	require.Equal(t, requestID, loggedID)

	observed.TakeAll()
	result, requestID = presenterRequest(t, server, `{
		first: spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{id about{displayName}}}}
		second: spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{id about{displayName}}}}
	}`)
	require.Len(t, result.Errors, 2)
	require.NotEqual(t, result.Errors[0].Extensions.ErrorID, result.Errors[1].Extensions.ErrorID)
	entries = observed.FilterMessage("graphql request failed").All()
	require.Len(t, entries, 2)
	for _, entry := range entries {
		require.Equal(t, requestID.String(), entry.ContextMap()["requestId"])
	}
}

// A malformed UUID argument, inline or as a variable, is invalid input, never an internal error (legacy scalar.uuid.ts:28-37).
func TestMalformedUUIDIsValidation(t *testing.T) {
	t.Parallel()
	server := adapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{}}}), true, false)
	for _, request := range []map[string]any{
		{"query": `{node(id:"not-a-uuid"){id}}`},
		{"query": `query($id:UUID!){node(id:$id){id}}`, "variables": map[string]any{"id": "not-a-uuid"}},
	} {
		body, err := json.Marshal(request)
		require.NoError(t, err)
		post := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Anonymous: true}), http.MethodPost,
			"/api/private/graphql", bytes.NewReader(body))
		post.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, post)
		var result presentedResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Len(t, result.Errors, 1, response.Body.String())
		require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code, response.Body.String())
		require.NotContains(t, result.Errors[0].Message, "not-a-uuid")
	}
}
