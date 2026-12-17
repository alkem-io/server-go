package graphql_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func TestSubscriptionSocketKeepsTheHandshakeAndLogsFrameErrors(t *testing.T) {
	t.Parallel()
	core, logs := observer.New(zap.InfoLevel)
	actor := uuid.New()
	es := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	graphql := adapter.NewServer(es, false, false)
	server := httptest.NewServer(logging.HTTP(zap.New(core), false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		graphql.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})))
	})))
	defer server.Close()
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		HTTPHeader:   http.Header{logging.RequestHeader: {"client-handshake"}},
		Subprotocols: []string{"graphql-transport-ws"},
	})
	require.NoError(t, err)
	if response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	defer func() { _ = conn.CloseNow() }()
	require.Equal(t, http.StatusSwitchingProtocols, response.StatusCode)
	require.Equal(t, "client-handshake", response.Header.Get(logging.RequestHeader))
	require.Empty(t, response.Header.Get(logging.ErrorHeader))
	var frame struct {
		Type    string `json:"type"`
		Payload []struct {
			Message    string
			Extensions struct{ ErrorID uuid.UUID }
		} `json:"payload"`
	}
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "connection_init"}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "connection_ack", frame.Type)
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"id": "normal", "type": "subscribe", "payload": map[string]string{"query": `{ __typename }`},
	}))
	messageType, data, err := conn.Read(t.Context())
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, messageType)
	expected := `{"payload":{"data":{"__typename":"Query"},"extensions":{"requestContext":{"requester":"` + actor.String() +
		`","effective":"` + actor.String() + `","anonymous":false}}},"id":"normal","type":"next"}`
	require.Equal(t, expected, string(data))
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "complete", frame.Type)
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"id": "mutation", "type": "subscribe", "payload": map[string]string{"query": `mutation SocketMutation { __typename }`},
	}))
	_, _, err = conn.Read(t.Context())
	require.NoError(t, err)
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "complete", frame.Type)
	mutations := logs.FilterMessage("graphql mutation started").All()
	require.Len(t, mutations, 1)
	require.Equal(t, "SocketMutation", mutations[0].ContextMap()["operationName"])
	require.Equal(t, "__typename", mutations[0].ContextMap()["operationFields"])
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"id": "invalid", "type": "subscribe", "payload": map[string]string{"query": `subscription RejectSubscription { missingField }`},
	}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "error", frame.Type)
	require.Len(t, frame.Payload, 1)
	id := frame.Payload[0].Extensions.ErrorID
	require.NotEqual(t, uuid.Nil, id)
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "complete", frame.Type)
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{
		"id": "malformed", "type": "subscribe", "payload": "not an object",
	}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "error", frame.Type)
	require.Len(t, frame.Payload, 1)
	require.Equal(t, "invalid json", frame.Payload[0].Message)
	malformedID := frame.Payload[0].Extensions.ErrorID
	require.NotEqual(t, uuid.Nil, malformedID)
	require.NotEqual(t, id, malformedID)
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool { return logs.FilterMessage("request completed").Len() == 1 }, time.Second, time.Millisecond)
	require.EqualValues(t, http.StatusSwitchingProtocols, logs.FilterMessage("request completed").All()[0].ContextMap()["status"])
	entries := logs.FilterMessage("graphql request failed").All()
	require.Len(t, entries, 2)
	require.Equal(t, id.String(), entries[0].ContextMap()["errorId"])
	require.Equal(t, "RejectSubscription", entries[0].ContextMap()["operationName"])
	require.Equal(t, "subscription", entries[0].ContextMap()["operationType"])
	require.Equal(t, "validation", entries[0].ContextMap()["phase"])
	require.Equal(t, malformedID.String(), entries[1].ContextMap()["errorId"])
	require.Equal(t, "transport", entries[1].ContextMap()["phase"])
}

func TestLegacySocketAdmissionRefusalCarriesLoggedReference(t *testing.T) {
	t.Parallel()
	core, logs := observer.New(zap.ErrorLevel)
	es := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	graphql := adapter.NewServer(es, false, false)
	server := httptest.NewServer(logging.HTTP(zap.New(core), false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		graphql.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Anonymous: true})))
	})))
	t.Cleanup(server.Close)
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		Subprotocols: []string{"graphql-ws"},
	})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	if response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	require.Empty(t, response.Header.Get(logging.ErrorHeader))
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "connection_init"}))
	var frame struct {
		Type    string
		Payload struct {
			Message    string
			Extensions struct{ ErrorID uuid.UUID }
		}
	}
	require.NoError(t, wsjson.Read(t.Context(), conn, &frame))
	require.Equal(t, "connection_error", frame.Type)
	require.Equal(t, "subscriptions need a signed-in session: forbidden", frame.Payload.Message)
	require.NotEqual(t, uuid.Nil, frame.Payload.Extensions.ErrorID)
	entries := logs.FilterMessage("graphql request failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, frame.Payload.Extensions.ErrorID.String(), entries[0].ContextMap()["errorId"])
}

func TestSocketUpgradeRefusalCarriesLoggedHeader(t *testing.T) {
	t.Parallel()
	core, logs := observer.New(zap.ErrorLevel)
	es := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	server := httptest.NewServer(logging.HTTP(zap.New(core), false)(adapter.NewServer(es, false, false)))
	t.Cleanup(server.Close)
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": {"https://other.invalid"}},
		Subprotocols: []string{"graphql-transport-ws"},
	})
	require.Error(t, err)
	require.Nil(t, conn)
	require.NotNil(t, response)
	t.Cleanup(func() { require.NoError(t, response.Body.Close()) })
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	id, err := uuid.Parse(response.Header.Get(logging.ErrorHeader))
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id)
	entries := logs.FilterMessage("request failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, id.String(), entries[0].ContextMap()["errorId"])
}

func TestProtocolValidationFailuresStayClientErrors(t *testing.T) {
	t.Parallel()
	core, logs := observer.New(zap.DebugLevel)
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	handler := adapter.NewServer(executable, false, false)
	for _, query := range []string{
		`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:1e400){edges{node{id}}}}`,
		`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:"yes"){edges{node{id}}}}`,
		`query {`,
	} {
		t.Run(query, func(t *testing.T) {
			logs.TakeAll()
			payload, err := json.Marshal(map[string]string{"query": query})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(app.WithRequestLogger(t.Context(), zap.New(core)), http.MethodPost, "/graphql", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var result presentedResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Equal(t, http.StatusUnprocessableEntity, response.Code)
			require.Nil(t, result.Data)
			require.NotEmpty(t, result.Errors)
			for _, failure := range result.Errors {
				require.Equal(t, "VALIDATION", failure.Extensions.Code)
			}
			entries := logs.FilterMessage("graphql request failed").All()
			require.NotEmpty(t, entries)
			for _, entry := range entries {
				require.Equal(t, zap.ErrorLevel, entry.Level)
				require.Equal(t, "VALIDATION", entry.ContextMap()["code"])
			}
		})
	}
}
