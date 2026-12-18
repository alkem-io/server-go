package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/99designs/gqlgen/graphql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func TestGraphQLHTTPErrorReferenceMatchesBodyAndLog(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, target, requestBody string
		status                            int
		message, code                     string
		count                             int
		public                            bool
	}{
		{"POST unreadable body", http.MethodPost, "/graphql", "", http.StatusOK, "internal error", "INTERNAL", 1, false},
		{"POST invalid JSON", http.MethodPost, "/graphql", `{"query":`, http.StatusBadRequest, "internal error", "INTERNAL", 1, false},
		{"POST invalid operation", http.MethodPost, "/graphql", `{"query":"query {"}`, http.StatusUnprocessableEntity, "invalid", "VALIDATION", 1, false},
		{"GET invalid operation", http.MethodGet, "/graphql?query=query+%7B", "", http.StatusUnprocessableEntity, "invalid", "VALIDATION", 1, false},
		{"GET malformed variables", http.MethodGet, "/graphql?query=%7Bviewer%7Bid%7D%7D&variables=%7B", "", http.StatusBadRequest, "variables could not be decoded", "", 1, false},
		{"GET malformed extensions", http.MethodGet, "/graphql?extensions=%7B", "", http.StatusBadRequest, "extensions could not be decoded", "", 1, false},
		{"unsupported transport", http.MethodPut, "/graphql", "", http.StatusBadRequest, "transport not supported", "", 1, false},
		{"POST execution error", http.MethodPost, "/graphql", `{"query":"{ viewer { matrix { expiresAt } } }"}`, http.StatusOK, "internal error", "INTERNAL", 1, false},
		{"multiple validation errors", http.MethodPost, "/graphql", `{"query":"{ missingField anotherMissingField }"}`, http.StatusUnprocessableEntity, "invalid", "VALIDATION", 2, false},
		{"every validation error gets a log", http.MethodPost, "/graphql", `{"query":"{ x01 x02 x03 x04 x05 x06 x07 x08 x09 x10 x11 x12 }"}`, http.StatusUnprocessableEntity, "invalid", "VALIDATION", 12, false},
		{"public mount refusal", http.MethodPost, "/graphql", `{"query":"{ viewer { session { authenticated } } }"}`, http.StatusOK, "operation not available on the public endpoint", "FORBIDDEN_OPERATION", 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stream bytes.Buffer
			schema := generated.NewExecutableSchema(generated.Config{Resolvers: scalarTestRoot{}})
			server := logging.HTTP(logging.New(&stream, "core", logging.Settings{}), false)(adapter.NewServer(schema, false, test.public))
			req := httptest.NewRequest(test.method, test.target, strings.NewReader(test.requestBody))
			req.Header.Set("Content-Type", "application/json")
			if test.name == "POST unreadable body" {
				req.Body = io.NopCloser(iotest.ErrReader(errors.New("private@example.test")))
			}
			var actor app.ActorContext
			if !test.public {
				actor = app.ActorContext{Requester: uuid.New(), Effective: uuid.New(), VerifiedEmail: "private@example.test"}
				req = req.WithContext(app.WithActor(req.Context(), actor))
			}
			w := httptest.NewRecorder()
			server.ServeHTTP(w, req)
			res := w.Result()
			t.Cleanup(func() { require.NoError(t, res.Body.Close()) })
			require.Equal(t, test.status, res.StatusCode)
			id, err := uuid.Parse(res.Header.Get(logging.ErrorHeader))
			require.NoError(t, err)
			require.NotEqual(t, uuid.Nil, id)
			var envelope struct {
				Errors []struct {
					Message    string
					Extensions struct {
						Code    string
						ErrorID uuid.UUID
					}
				}
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))
			require.Len(t, envelope.Errors, test.count)
			require.Equal(t, id, envelope.Errors[0].Extensions.ErrorID)
			bodyIDs := make([]uuid.UUID, 0, test.count)
			for _, gqlErr := range envelope.Errors {
				require.Equal(t, test.message, gqlErr.Message)
				require.Equal(t, test.code, gqlErr.Extensions.Code)
				require.NotEqual(t, uuid.Nil, gqlErr.Extensions.ErrorID)
				require.NotContains(t, bodyIDs, gqlErr.Extensions.ErrorID)
				bodyIDs = append(bodyIDs, gqlErr.Extensions.ErrorID)
			}
			classification := map[string]string{
				"POST unreadable body": "request_body_unreadable", "POST invalid JSON": "request_json_invalid",
				"GET malformed variables":  "variables_json_invalid",
				"GET malformed extensions": "extensions_json_invalid", "unsupported transport": "unsupported_transport",
			}
			var logged []uuid.UUID
			for _, line := range bytes.Split(bytes.TrimSpace(stream.Bytes()), []byte("\n")) {
				var event struct {
					Event         string
					Level         string
					ErrorID       uuid.UUID
					ActorID       uuid.UUID
					RequesterID   uuid.UUID
					Reason        string
					Stack         string
					ErrorCount    int
					GraphQLErrors []struct{ ErrorID uuid.UUID }
				}
				require.NoError(t, json.Unmarshal(line, &event))
				require.Empty(t, event.Stack)
				if event.Level == "error" {
					logged = append(logged, event.ErrorID)
					require.Equal(t, actor.Effective, event.ActorID)
					require.Equal(t, actor.Requester, event.RequesterID)
					require.Equal(t, classification[test.name], event.Reason)
				}
				if event.Event == "request completed" {
					require.Equal(t, test.count, event.ErrorCount)
					ids := make([]uuid.UUID, len(event.GraphQLErrors))
					for i, failure := range event.GraphQLErrors {
						ids[i] = failure.ErrorID
					}
					require.ElementsMatch(t, bodyIDs, ids)
				}
			}
			require.ElementsMatch(t, bodyIDs, logged)
			require.NotContains(t, stream.String(), "private@example.test")
		})
	}
}

func TestResolverPanicKeepsFramesAndErrorReference(t *testing.T) {
	t.Parallel()
	const private = "private-resolver-panic@example.test"
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	es := generated.NewExecutableSchema(generated.Config{Resolvers: loggedMutation{panicValue: private}})
	server := logging.HTTP(logger, false)(adapter.NewServer(es, false, false))
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(
		`{"query":"mutation PanicWitness { deletePost(id:\"00000000-0000-0000-0000-000000000123\"){deletedId} }"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	id := w.Header().Get(logging.ErrorHeader)
	require.NoError(t, uuid.Validate(id))
	require.Contains(t, w.Body.String(), `"errorId":"`+id+`"`)
	require.Contains(t, w.Body.String(), `"message":"internal error"`)
	require.NotContains(t, w.Body.String(), private)
	require.NotContains(t, w.Body.String(), "server_test.go")

	logs := output.String()
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)
	var failure map[string]any
	require.NoError(t, json.Unmarshal(lines[0], &failure))
	require.Equal(t, "graphql request failed", failure["event"])
	require.Equal(t, id, failure["errorId"])
	require.Equal(t, true, failure["panic"])
	require.Equal(t, "GraphQL resolver panicked", failure["errorMessage"])
	require.Contains(t, failure["stack"], "loggedMutation.DeletePost")
	require.Contains(t, failure["stack"], "server_test.go:")
	require.NotContains(t, logs, private)
	require.NotContains(t, string(lines[1]), `"stack":`)
}

func TestGraphQLPartialErrorsAreOnTheHTTPCompletion(t *testing.T) {
	t.Parallel()
	var stream bytes.Buffer
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: scalarTestRoot{}})
	router := chi.NewRouter()
	router.Use(logging.HTTP(logging.New(&stream, "core", logging.Settings{}), false))
	router.Handle("/graphql", adapter.NewServerWithExtensionsForTest(schema, []graphql.HandlerExtension{scalarTestInterceptor{fail: true}}))
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(
		`{"query":"query AccountTab { viewer { __typename matrix { PrivateAlias: expiresAt } language } }"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var response struct {
		Data   json.RawMessage
		Errors []struct {
			Path       []string
			Extensions struct{ ErrorID uuid.UUID }
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.JSONEq(t, `{"viewer":{"__typename":"Viewer","matrix":null,"language":null}}`, string(response.Data))
	require.Len(t, response.Errors, 2)
	pathsByID := make(map[uuid.UUID]string, len(response.Errors))
	for _, failure := range response.Errors {
		pathsByID[failure.Extensions.ErrorID] = strings.Join(failure.Path, ".")
	}
	require.Contains(t, w.Body.String(), "PrivateAlias")
	require.NotContains(t, stream.String(), "PrivateAlias")

	lines := bytes.Split(bytes.TrimSpace(stream.Bytes()), []byte("\n"))
	require.Len(t, lines, 3)
	var completion struct {
		Event, Message, Outcome string
		Status, ErrorCount      int
		GraphQLErrors           []struct {
			ErrorID    uuid.UUID
			Code, Path string
		}
	}
	require.NoError(t, json.Unmarshal(lines[2], &completion))
	require.Equal(t, "request completed", completion.Event)
	require.Equal(t, "error", completion.Outcome)
	require.Equal(t, http.StatusOK, completion.Status)
	require.Equal(t, 2, completion.ErrorCount)
	require.Contains(t, completion.Message, "query AccountTab")
	require.Contains(t, completion.Message, "GraphQL errors=2")
	require.Len(t, completion.GraphQLErrors, 2)
	for _, failure := range completion.GraphQLErrors {
		switch failure.Path {
		case "viewer.matrix.expiresAt":
			require.Equal(t, "UNAVAILABLE", failure.Code)
			require.Equal(t, "viewer.matrix.PrivateAlias", pathsByID[failure.ErrorID])
		case "viewer.language":
			require.Equal(t, "CANCELED", failure.Code)
			require.Equal(t, "viewer.language", pathsByID[failure.ErrorID])
		default:
			t.Fatalf("unexpected logged GraphQL field path %q", failure.Path)
		}
		require.Contains(t, completion.Message, failure.Path+" "+failure.Code+" ("+failure.ErrorID.String()+")")
	}
	require.Contains(t, stream.String(), `"code":"CANCELED"`)
	require.NotContains(t, stream.String(), `"code":"INTERNAL"`)
}

func TestGraphQLLogsWhatRanAndWhyItFailed(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, query, phase, code, roots, shape, rule string
		status                                               int
		failure                                              error
	}{
		{"UpdatePost", http.MethodPost, `mutation UpdatePost($id: UUID!, $tags: [String!]) {
			AliasPrivatePerson: updatePost(id: $id, tags: $tags, content: "literal-private@example.test") { node { id unknownNestedField } }
			unknownRootField
		}`, "validation", "VALIDATION", "updatePost", "{updatePost{node{id unknownNestedField } } unknownRootField }", "FieldsOnCorrectType", http.StatusUnprocessableEntity, nil},
		{"UnknownInputType", http.MethodPost, `mutation UnknownInputType($privateVariable: [UnknownInput!]!) {
			deletePost(id: $privateVariable) { deletedId }
		}`, "validation", "VALIDATION", "deletePost", "type UnknownInput {deletePost{deletedId } }", "KnownTypeNames", http.StatusUnprocessableEntity, nil},
		{"UnknownInlineType", http.MethodPost, `mutation UnknownInlineType { ... on UnknownInline { privateSelection } }`,
			"validation", "VALIDATION", "", "{... on UnknownInline }", "KnownTypeNames", http.StatusUnprocessableEntity, nil},
		{"UnknownFragmentType", http.MethodPost, `mutation UnknownFragmentType { ...PrivateFragment }
		fragment PrivateFragment on UnknownFragment { privateSelection }`,
			"validation", "VALIDATION", "", "{... on UnknownFragment }", "KnownTypeNames", http.StatusUnprocessableEntity, nil},
		{"RemovePost", http.MethodPost, `mutation RemovePost($id: UUID!) { deletePost(id:$id){deletedId} }`,
			"execution", "FORBIDDEN", "deletePost", "{deletePost{deletedId } }", "", http.StatusOK, domain.ErrForbidden},
		{"Timeout", http.MethodPost, `mutation Timeout($id: UUID!) { deletePost(id:$id){deletedId} }`,
			"execution", "INTERNAL", "deletePost", "{deletePost{deletedId } }", "", http.StatusOK,
			logging.Diagnostic("acquire database connection").Wrap(errors.Join(context.DeadlineExceeded, errors.New("private-resolver@example.test")))},
		{"RemovePost", http.MethodPost, `mutation RemovePost($id: UUID!) { ...Removal } fragment Removal on Mutation {
			deletePost(id:$id){deletedId} other: deletePost(id:$id){deletedId}
		}`, "", "", "deletePost,deletePost", "", "", http.StatusOK, nil},
		{"InlineRemoval", http.MethodPost, `mutation InlineRemoval($id: UUID!) { ...Removal }
		fragment Removal on Mutation { ... on Mutation { deletePost(id:$id){deletedId} } }`,
			"execution", "FORBIDDEN", "deletePost", "{{{deletePost{deletedId } }}}", "", http.StatusOK, domain.ErrForbidden},
		{"RemovePost", http.MethodGet, `mutation RemovePost { deletePost(id:"00000000-0000-0000-0000-000000000123"){deletedId} }`,
			"transport", "HTTP_406", "deletePost", "{deletePost{deletedId } }", "", http.StatusNotAcceptable, nil},
	} {
		t.Run(test.name+"/"+test.phase, func(t *testing.T) {
			var stream bytes.Buffer
			schema := generated.NewExecutableSchema(generated.Config{Resolvers: loggedMutation{failure: test.failure}})
			router := chi.NewRouter()
			router.Use(logging.HTTP(logging.New(&stream, "core", logging.Settings{}), false))
			router.Handle("/graphql", adapter.NewServer(schema, false, false))
			body, err := json.Marshal(map[string]any{
				"query":         test.query,
				"operationName": test.name,
				"variables":     map[string]any{"id": uuid.New(), "tags": []string{"variable-private@example.test"}},
			})
			require.NoError(t, err)
			path := "/graphql"
			if test.method == http.MethodGet {
				path += "?" + url.Values{"query": {test.query}, "operationName": {test.name}}.Encode()
			}
			req := httptest.NewRequest(test.method, path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, test.status, w.Code, w.Body.String())
			var event map[string]any
			lines := bytes.Split(bytes.TrimSpace(stream.Bytes()), []byte("\n"))
			require.NotEmpty(t, lines)
			require.NoError(t, json.Unmarshal(lines[0], &event))
			require.Equal(t, "/graphql", event["route"])
			require.Equal(t, test.method, event["method"])
			require.Equal(t, test.name, event["operationName"])
			require.Equal(t, "mutation", event["operationType"])
			roots, _ := event["operationFields"].(string)
			require.Equal(t, test.roots, roots)
			require.Contains(t, event["message"], test.method+" /graphql mutation "+test.name)
			if test.phase == "" {
				require.Equal(t, "request completed", event["event"])
				require.Contains(t, event["message"], "200 in ")
				require.Equal(t, "success", event["outcome"])
			} else {
				require.Equal(t, "graphql request failed", event["event"])
				require.Contains(t, event["message"], test.phase+" "+test.code)
				require.Equal(t, test.phase, event["phase"])
				require.Equal(t, test.code, event["code"])
				require.Equal(t, test.shape, event["queryShape"])
				if test.failure != nil {
					require.Equal(t, "Mutation.deletePost", event["resolverField"])
				}
				if test.code == "INTERNAL" {
					require.Contains(t, event["message"], "acquire database connection: context deadline exceeded")
					require.NotContains(t, w.Body.String(), "acquire database connection")
				}
				ref, err := uuid.Parse(w.Header().Get(logging.ErrorHeader))
				require.NoError(t, err)
				require.Equal(t, ref.String(), event["errorId"])
			}
			if test.rule != "" {
				require.Equal(t, test.rule, event["validationRule"])
				require.Positive(t, event["line"].(float64))
				require.Positive(t, event["column"].(float64))
			}
			for _, secret := range []string{"literal-private", "variable-private", "private-resolver", "AliasPrivatePerson", "privateVariable", "PrivateFragment", "privateSelection", "Cannot query field", "Unknown type"} {
				require.NotContains(t, stream.String(), secret)
			}
		})
	}
}

type loggedMutation struct {
	generated.ResolverRoot
	generated.MutationResolver
	failure    error
	panicValue string
}

func (m loggedMutation) Mutation() generated.MutationResolver { return m }

func (m loggedMutation) DeletePost(_ context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	if m.panicValue != "" {
		panic(m.panicValue)
	}
	if m.failure != nil {
		return nil, m.failure
	}
	return &model.DeleteResult{DeletedID: id}, nil
}

func TestPlainScalarFieldsRespectResolversInterceptorsAndInvalidNulls(t *testing.T) {
	t.Parallel()
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: scalarTestRoot{}})
	read := func(additional ...graphql.HandlerExtension) (string, uuid.UUID) {
		t.Helper()
		server := adapter.NewServer(schema, false, false)
		if len(additional) > 0 {
			server = adapter.NewServerWithExtensionsForTest(schema, additional)
		}
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
			`{"query":"{ viewer { session { auth: authenticated } matrix { expiry: expiresAt } } node(id: \"00000000-0000-0000-0000-000000000001\") { ... on Document { saveServiceAvailable } } }"}`))
		request.Header.Set("Content-Type", "application/json")
		// The constructed server owns this decision even if its caller supplies a value.
		request = request.WithContext(context.WithValue(request.Context(), generated.PlainScalarFieldsKey{}, true))
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var result presentedResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Len(t, result.Errors, 1)
		id := result.Errors[0].Extensions.ErrorID
		require.NotEqual(t, uuid.Nil, id)
		body := strings.Replace(response.Body.String(), `"errorId":"`+id.String()+`"`, `"errorId":"<reference>"`, 1)
		return body, id
	}
	fast, fastID := read()
	require.Contains(t, fast, `"auth":false`)
	require.Contains(t, fast, `"path":["viewer","matrix","expiry"]`)
	require.Contains(t, fast, `"matrix":null`)
	require.Contains(t, fast, `"saveServiceAvailable":true`)
	checked, checkedID := read(scalarTestInterceptor{})
	require.NotEqual(t, fastID, checkedID)
	require.Equal(t, fast, checked)
	intercepted, _ := read(scalarTestInterceptor{replace: true})
	require.Contains(t, intercepted, `"auth":true`)
}

type scalarTestRoot struct{ generated.ResolverRoot }
type scalarTestQuery struct{ generated.QueryResolver }
type scalarTestDocument struct{ generated.DocumentResolver }

func (scalarTestRoot) Query() generated.QueryResolver       { return scalarTestQuery{} }
func (scalarTestRoot) Document() generated.DocumentResolver { return scalarTestDocument{} }

func (scalarTestQuery) Viewer(context.Context) (*model.Viewer, error) {
	return &model.Viewer{Session: &model.SessionInfo{}, Matrix: &model.MatrixAccess{}}, nil
}

func (scalarTestQuery) Node(context.Context, uuid.UUID) (model.Node, error) {
	return &model.Document{}, nil
}

func (scalarTestDocument) SaveServiceAvailable(context.Context, *model.Document) (*bool, error) {
	available := true
	return &available, nil
}

type scalarTestInterceptor struct{ replace, fail bool }

func (scalarTestInterceptor) ExtensionName() string                   { return "ScalarTest" }
func (scalarTestInterceptor) Validate(graphql.ExecutableSchema) error { return nil }

func (s scalarTestInterceptor) InterceptField(ctx context.Context, next graphql.Resolver) (any, error) {
	field := graphql.GetFieldContext(ctx)
	if s.replace && field.Object == "SessionInfo" && field.Field.Name == "authenticated" {
		return true, nil
	}
	if s.fail {
		switch {
		case field.Object == "MatrixAccess" && field.Field.Name == "expiresAt":
			return nil, domain.ErrUnavailable
		case field.Object == "Viewer" && field.Field.Name == "language":
			return nil, context.Canceled
		}
	}
	return next(ctx)
}
