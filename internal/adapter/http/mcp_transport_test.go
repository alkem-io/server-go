package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/logging"
)

type mcpPanicRepository struct{ app.Guard }

func (mcpPanicRepository) ActorMayActAs(_ context.Context, requester, effective uuid.UUID) (app.ActingIdentity, error) {
	return app.ActingIdentity{Requester: requester, Effective: effective}, nil
}

func (mcpPanicRepository) ReadMCPChoice(context.Context, []string) (string, []string, error) {
	return "user", nil, nil
}

func (mcpPanicRepository) CheckPrivilege(context.Context, uuid.UUID, uuid.UUID, credential.Privilege) (bool, error) {
	panic("private fixture panic value")
}

func TestMCPHandlerPanicReturnsCorrelatedInternalError(t *testing.T) {
	log, captured := observer.New(zap.ErrorLevel)
	repo := mcpPanicRepository{}
	transport := newMCPTransport(app.WhiteboardEditService{Delegation: repo, Guard: repo}, app.MCPResourceService{}, repo)
	actor := uuid.New()
	ctx := app.WithRequestLogger(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}), zap.New(log))
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, MCPRoute, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
		reply := httptest.NewRecorder()
		exchange := &mcpAuthResponse{ResponseWriter: reply, request: r}
		transport.ServeHTTP(exchange, r.WithContext(context.WithValue(r.Context(), mcpExchangeKey{}, exchange)))
		return reply
	}
	reply := request(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit_whiteboard_elements","arguments":{"whiteboardId":%q,"operations":[{"op":"remove","elementId":"board"}]}}}`, uuid.New()))
	require.Equal(t, http.StatusOK, reply.Code)
	msg, err := jsonrpc.DecodeMessage(reply.Body.Bytes())
	require.NoError(t, err)
	var wire *jsonrpc.Error
	require.ErrorAs(t, msg.(*jsonrpc.Response).Error, &wire)
	require.EqualValues(t, jsonrpc.CodeInternalError, wire.Code)
	id := reply.Header().Get(logging.ErrorHeader)
	require.NoError(t, uuid.Validate(id))
	require.JSONEq(t, fmt.Sprintf(`{"errorId":%q}`, id), string(wire.Data))
	require.NotContains(t, reply.Body.String(), "private fixture panic value")
	require.Equal(t, 1, captured.FilterMessage("MCP handler panic").Len())
	require.Equal(t, id, captured.All()[0].ContextMap()["errorId"])
	reply = request(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	require.Equal(t, http.StatusOK, reply.Code)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":2,"result":{}}`, reply.Body.String())
}
