package http

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/cors"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/logging"
)

// MCPRoute serves admission and tool dispatch, including the Collab whiteboard tool.
const MCPRoute = "/rest/mcp"

const whiteboardTool = "edit_whiteboard_elements"
const mcpProtocolVersion = "2025-11-25"
const whiteboardToolDescription = `Edit a live whiteboard with ordered addShape, addText, connect, setText or remove operations. Additions without explicit x/y use compact horizontal rows below existing content. addText without width sizes naturally; width wraps text at the same fontSize with a canonical minimum width and derived height. Supplying addText height is unsupported and rejected; addShape height remains supported. IDs reference existing elements from analyze_whiteboard. Edits merge with concurrent collaborators and succeed only after durable persistence. Requires UPDATE_CONTENT access. An indeterminate-after-go outcome must not be automatically replayed.`

const whiteboardToolSchema = `{"type":"object","required":["whiteboardId","operations"],"additionalProperties":false,"properties":{
 "whiteboardId":{"type":"string","format":"uuid"},"operations":{"type":"array","minItems":1,"items":{"oneOf":[
 {"type":"object","required":["op","shape"],"additionalProperties":false,"properties":{
  "op":{"const":"addShape"},"shape":{"enum":["rectangle","ellipse","diamond"]},"label":{"type":"string"},
  "strokeColor":{"type":"string"},"fillColor":{"type":"string"},"x":{"type":"number"},"y":{"type":"number"},
  "width":{"type":"number","exclusiveMinimum":0},"height":{"type":"number","exclusiveMinimum":0}}},
 {"type":"object","required":["op","text"],"additionalProperties":false,"properties":{
  "op":{"const":"addText"},"text":{"type":"string"},"fontSize":{"type":"number","exclusiveMinimum":0},
  "strokeColor":{"type":"string"},"x":{"type":"number"},"y":{"type":"number"},"width":{"type":"number","exclusiveMinimum":0}}},
 {"type":"object","required":["op","fromId","toId"],"additionalProperties":false,"properties":{
  "op":{"const":"connect"},"fromId":{"type":"string"},"toId":{"type":"string"},"arrowLabel":{"type":"string"}}},
 {"type":"object","required":["op","elementId","text"],"additionalProperties":false,"properties":{
  "op":{"const":"setText"},"elementId":{"type":"string"},"text":{"type":"string"}}},
 {"type":"object","required":["op","elementId"],"additionalProperties":false,"properties":{
  "op":{"const":"remove"},"elementId":{"type":"string"}}}
 ]}}}}`

func MCP(auth middleware.AuthConfig, logger *zap.Logger, service app.WhiteboardEditService, origins []string, keys *app.APIKeyService, resources app.MCPResourceService, choices app.MCPChoiceReader) http.Handler {
	auth.Dev.Enabled = false
	transport := newMCPTransport(service, resources, choices)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !app.ActorFrom(r.Context()).Authentication.Authenticated {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(origins, origin) {
			writeError(w, http.StatusForbidden, "FORBIDDEN")
			return
		}
		if r.Header.Get("MCP-Protocol-Version") == "" {
			r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
		}
		if r.Method == http.MethodPost && !readMCPEntity(w, r) {
			return
		}
		exchange := w.(*mcpAuthResponse)
		exchange.request = r
		transport.ServeHTTP(exchange, r.WithContext(context.WithValue(r.Context(), mcpExchangeKey{}, exchange)))
	})
	authenticated := middleware.Auth(auth, logger, handler)
	entry := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrapped := &mcpAuthResponse{ResponseWriter: w}
		plaintext, supplied := mcpAPIKey(r)
		if !supplied {
			authenticated.ServeHTTP(wrapped, r)
			return
		}
		actor, scopes, err := keys.Admit(r.Context(), plaintext)
		if err != nil {
			wrapped.keyRefusal(err)
			return
		}
		ctx := context.WithValue(app.WithActor(r.Context(), actor), mcpScopeKey{}, scopes)
		handler.ServeHTTP(wrapped, r.WithContext(ctx))
	})
	return cors.Handler(cors.Options{
		AllowedOrigins:   origins,
		AllowedMethods:   []string{http.MethodPost, http.MethodOptions},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "MCP-Protocol-Version", "Mcp-Method", "Mcp-Name", "X-Alkemio-On-Behalf-Of", "X-MCP-API-Key"},
		ExposedHeaders:   []string{logging.RequestHeader, logging.ErrorHeader},
		AllowCredentials: true,
	})(middleware.RequestID(logger, entry))
}

// Check the entire bounded entity before dispatch. The SDK's stream transport accepts
// a concatenated body and opens SSE for subscriptions/listen even in JSON mode.
func readMCPEntity(w http.ResponseWriter, r *http.Request) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		return true // the SDK reports the unsupported media type
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	var size *http.MaxBytesError
	if errors.As(err, &size) {
		http.Error(w, "request body exceeds 262144 bytes", http.StatusRequestEntityTooLarge)
		return false
	}
	if err != nil || !json.Valid(body) {
		http.Error(w, "invalid JSON request body", http.StatusBadRequest)
		return false
	}
	message, _ := jsonrpc.DecodeMessage(body)
	if request, ok := message.(*jsonrpc.Request); ok {
		switch request.Method {
		case "prompts/list", "prompts/get", "logging/setLevel", "completion/complete",
			"resources/subscribe", "resources/unsubscribe", "subscriptions/listen":
			if request.ID.IsValid() {
				failure := mcpWireError(w, jsonrpc.CodeMethodNotFound, "", "Method not found")
				reply, _ := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: request.ID, Error: failure})
				writeJSON(w, http.StatusOK, json.RawMessage(reply))
			} else {
				w.WriteHeader(http.StatusAccepted)
			}
			return false
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return true
}

type mcpAuthResponse struct {
	http.ResponseWriter
	refused bool
	request *http.Request
	method  string
}

func (w *mcpAuthResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpAuthResponse) keyRefusal(err error) {
	if errors.Is(err, app.ErrUnauthenticated) || errors.Is(err, domain.ErrNotFound) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Retry-After", "5")
	mcpAuthError(w.ResponseWriter, http.StatusServiceUnavailable, -32000, "Wait five seconds, then retry authentication.")
}

func (w *mcpAuthResponse) WriteHeader(status int) {
	if status == http.StatusUnauthorized {
		w.refused = true
		w.Header().Set("WWW-Authenticate", "Bearer")
		mcpAuthError(w.ResponseWriter, status, -32001, "Sign in or send a valid MCP API key.")
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpAuthResponse) Write(body []byte) (int, error) {
	if w.refused {
		return len(body), nil
	}
	if w.request == nil || w.Header().Get(logging.ErrorHeader) != "" ||
		w.Header().Get("Content-Type") != "application/json" || !bytes.Contains(body, []byte(`"error"`)) {
		return w.ResponseWriter.Write(body)
	}
	message, err := jsonrpc.DecodeMessage(body)
	response, ok := message.(*jsonrpc.Response)
	if err != nil || !ok || response.Error == nil {
		return w.ResponseWriter.Write(body)
	}
	wire, _ := errors.AsType[*jsonrpc.Error](response.Error)
	text := "MCP request failed"
	if wire.Code == jsonrpc.CodeInvalidParams {
		text = "Invalid request parameters"
		switch w.method {
		case "tools/call":
			text = mcpArguments
		case "resources/read":
			text = mcpResourceAddress
		}
	}
	response.Error = mcpWireError(w.ResponseWriter, wire.Code, "", text)
	encoded, _ := jsonrpc.EncodeMessage(response)
	w.Header().Del("Content-Length")
	if _, err := w.ResponseWriter.Write(encoded); err != nil {
		return 0, err
	}
	return len(body), nil
}

func mcpAuthError(w http.ResponseWriter, status int, code int64, message string) {
	writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": nil, "error": mcpWireError(w, code, "", message)})
}

func callWhiteboardTool(w http.ResponseWriter, ctx context.Context, service app.WhiteboardEditService, _ app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var args struct {
		WhiteboardID uuid.UUID                 `json:"whiteboardId"`
		Operations   []app.WhiteboardOperation `json:"operations"`
	}
	if _, err := app.DecodeStrictJSON(arguments, &args, "whiteboardId", "operations"); err != nil {
		return mcpWhiteboardResult(w, ctx, app.WhiteboardEditResult{}, domain.ErrInvalid, uuid.Nil, 0)
	}
	result, err := service.Edit(ctx, args.WhiteboardID, args.Operations)
	return mcpWhiteboardResult(w, ctx, result, err, args.WhiteboardID, len(args.Operations))
}

func mcpWhiteboardResult(w http.ResponseWriter, ctx context.Context, result app.WhiteboardEditResult, err error, board uuid.UUID, operations int) *mcpResult {
	entry := ctx.Value(mcpAuditKey{}).(*audit.Write)
	if board != uuid.Nil {
		entry.SubjectID = &board
	}
	switch {
	case errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrNotFound), result.Outcome == "forbidden":
		entry.Outcome = audit.OutcomeRefused
		return mcpToolFailure(w, "FORBIDDEN", mcpWriteTarget)
	case errors.Is(err, domain.ErrInvalid), errors.Is(err, app.ErrFileMIME), errors.Is(err, app.ErrFileSize), errors.Is(err, app.ErrFileQuota):
		result.Outcome = "invalid"
	case err != nil:
		return mcpToolFailure(w, "UNAVAILABLE", mcpWriteRetry)
	}
	entry.Outcome = audit.Outcome(cmp.Or(result.Outcome, string(audit.OutcomeFailed)))
	if result.Outcome == app.WhiteboardEditSuccess {
		entry.Outcome = audit.OutcomeCompleted
	}
	return whiteboardToolResult(w, result, board, operations)
}

type mcpScopeKey struct{}

func mcpHasScope(ctx context.Context, operation string) bool {
	scopes, isKey := ctx.Value(mcpScopeKey{}).([]string)
	return !isKey || slices.Contains(scopes, operation)
}

func mcpAPIKey(r *http.Request) (string, bool) {
	if values := r.Header.Values("X-MCP-API-Key"); len(values) > 0 {
		if len(values) != 1 {
			return "", true
		}
		return values[0], true
	}
	if headers := r.Header.Values("Authorization"); len(headers) != 0 {
		fields := strings.Fields(headers[0])
		if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") && strings.HasPrefix(fields[1], app.APIKeyPrefix) {
			if len(headers) != 1 {
				return "", true
			}
			return fields[1], true
		}
	}
	return "", false
}

func mcpActingSubject(r *http.Request) (*uuid.UUID, error) {
	headers := r.Header.Values("X-Alkemio-On-Behalf-Of")
	if len(headers) == 0 {
		return nil, nil
	}
	id, err := uuid.Parse(headers[0])
	if len(headers) != 1 || err != nil || id == uuid.Nil {
		return nil, domain.ErrInvalid
	}
	return &id, nil
}

func whiteboardToolResult(w http.ResponseWriter, result app.WhiteboardEditResult, id uuid.UUID, operationCount int) *mcpResult {
	payload := struct {
		app.WhiteboardEditResult
		ErrorID           *uuid.UUID `json:"errorId,omitempty"`
		Message           string     `json:"message,omitempty"`
		Updated           bool       `json:"updated,omitempty"`
		WhiteboardID      *uuid.UUID `json:"whiteboardId,omitempty"`
		AppliedOperations int        `json:"appliedOperations,omitempty"`
	}{WhiteboardEditResult: result}
	success := result.Outcome == app.WhiteboardEditSuccess
	if success {
		payload.Updated, payload.WhiteboardID, payload.AppliedOperations = operationCount != 0, &id, operationCount
	} else {
		errorID := logging.ErrorID(w, "MCP_TOOL_FAILED")
		payload.ErrorID, payload.Message = &errorID, mcpWriteRetry
		switch result.Outcome {
		case "invalid":
			payload.Message = "Check the operation or scene fields against the tool’s input schema, then submit again."
		case app.WhiteboardEditIndeterminate:
			payload.Message = "Read the target to check whether the change landed before submitting another write."
		}
	}
	return mcpJSONResult(w, payload, !success, mcpWriteRetry)
}
