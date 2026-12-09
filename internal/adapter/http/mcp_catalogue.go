package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/logging"
)

const (
	mcpArguments       = "Check the arguments against this tool’s input schema, then submit again."
	mcpResourceAddress = "Use an address from resources/list or resources/templates/list."
	mcpReadTarget      = "Use an address or ID your current account can read."
	mcpWriteTarget     = "Choose a target you can edit and a source you can read."
	mcpReadRetry       = "Retry the read. If it still fails, give support the error ID."
	mcpWriteRetry      = "Check the target before retrying. Give support the error ID if you cannot confirm the write."
)

type mcpResult = mcp.CallToolResult
type mcpExchangeKey struct{}

type mcpAuditKey struct{}

type mcpProtocol struct {
	edit      app.WhiteboardEditService
	resources app.MCPResourceService
	choices   app.MCPChoiceReader
	tools     map[string]int
	next      mcp.MethodHandler
}

func newMCPTransport(edit app.WhiteboardEditService, resources app.MCPResourceService, choices app.MCPChoiceReader) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "alkemio-mcp-server", Version: "1.0.0"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{"2025-06-18", mcpProtocolVersion, "2026-07-28"},
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Resources: &mcp.ResourceCapabilities{}},
		SetCacheable: func(_ context.Context, _ mcp.Request, cache *mcp.Cacheable) {
			cache.TTLMs, cache.CacheScope = 0, "private"
		},
	})
	protocol := mcpProtocol{edit: edit, resources: resources, choices: choices, tools: make(map[string]int)}
	registerMCPTools(server, &protocol)
	registerMCPResources(server, resources)
	server.AddReceivingMiddleware(protocol.receive)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, DisableLocalhostProtection: true,
		OnRequestSummary: func(ctx context.Context, summary mcp.StreamableHTTPRequestSummary) {
			ctx.Value(mcpExchangeKey{}).(*mcpAuthResponse).method = summary.Method
		},
	})
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	call        func(http.ResponseWriter, context.Context, app.WhiteboardEditService, app.MCPResourceService, json.RawMessage) *mcpResult
	write       bool
	output      string
}

const mcpEditOutput = `{"type":"object","required":["outcome","whiteboardId"],"properties":{"outcome":{"const":"durable-success"},"whiteboardId":{"type":"string"},
	"updated":{"type":"boolean"},"appliedOperations":{"type":"integer"},"addedElementIds":{"type":"array","items":{"type":"string"}},"summary":{"type":"array"}}}`

const mcpCreateOutput = `{"type":"object","required":["created","calloutId","whiteboard"],"properties":{"created":{"const":true},"calloutId":{"type":"string"},
	"spaceId":{"type":"string"},"contributionId":{"type":"string"},"whiteboard":{"type":"object","required":["id","nameID","displayName"],
	"properties":{"id":{"type":"string"},"nameID":{"type":"string"},"displayName":{"type":"string"},"url":{"type":"string"}}}},
	"anyOf":[{"required":["spaceId"]},{"required":["contributionId"]}]}`

var mcpTools = []mcpTool{
	{whiteboardTool, whiteboardToolDescription, json.RawMessage(whiteboardToolSchema), callWhiteboardTool, true, mcpEditOutput},
	{"analyze_whiteboard", "Analyze live whiteboard text, elements, structure or semantic connections.",
		json.RawMessage(`{"type":"object","required":["whiteboardId"],"properties":{"whiteboardId":{"type":"string","format":"uuid"},"analysisType":{"type":"string","enum":["summary","elements","text","structure","semantic"],"default":"summary"}}}`),
		callAnalyzeWhiteboard, false, `{"type":"object","properties":{
			"profile":{"type":"object"},"statistics":{"type":"object"},"hasContent":{"type":"boolean"},"elements":{"type":"array"},"count":{"type":"integer"},
			"textContent":{"type":"array"},"allText":{"type":"string"},"elementsByType":{"type":"object"},"boundingBox":{"type":["object","null"]},"typeCount":{"type":"integer"},
			"title":{"type":"string"},"description":{"type":"string"},"texts":{"type":"array"},"stats":{"type":"object"},"hint":{"type":"string"},"connections":{"type":"array"},"clusters":{"type":"array"}},
			"anyOf":[{"required":["profile","statistics","hasContent"]},{"required":["elements","count"]},{"required":["textContent","allText","count"]},
			{"required":["elementsByType","boundingBox","typeCount"]},{"required":["title","texts","stats","hint"]}]}`},
	{"list_whiteboards", "List and discover readable whiteboards, optionally limited to your contributions.",
		json.RawMessage(`{"type":"object","properties":{"cursor":{"type":"string"},"filter":{"type":"string","enum":["my_contributions","all_accessible"],"default":"all_accessible"},"limit":{"type":"number","default":20,"maximum":100},"sortBy":{"type":"string","enum":["recent","oldest","name"],"default":"recent"}}}`),
		callListWhiteboards, false, `{"type":"object","required":["whiteboards","summary"],"properties":{"whiteboards":{"type":"array","items":{"type":"object","required":["id","name"]}},
			"summary":{"type":"object","required":["totalFound","filter","sortBy","userId","hasMore"],"properties":{"totalFound":{"type":"integer"},"filter":{"type":"string"},"sortBy":{"type":"string"},"userId":{"type":"string"},"hasMore":{"type":"boolean"}}},"nextCursor":{"type":"string"}}}`},
	{"analyze_contributions", "Analyze your readable contributions, or responses in a callout or space.",
		json.RawMessage(`{"type":"object","required":["scope"],"properties":{"cursor":{"type":"string"},"scope":{"type":"string","description":"my_contributions, callout:{uuid}, or space:{uuid or handle}"},"analysisType":{"type":"string","enum":["summary","content","semantic"],"default":"summary"},"limit":{"type":"number","default":20,"maximum":50},"contributionTypes":{"type":"array","items":{"type":"string","enum":["post","whiteboard","link","memo"]}}}}`),
		callAnalyzeContributions, false, `{"type":"object","required":["userId","hasMore"],"properties":{"userId":{"type":"string"},"hasMore":{"type":"boolean"},"nextCursor":{"type":"string"},
			"scope":{"type":"string"},"summary":{"type":"object"},"recentActivity":{"type":"array"},"totalAnalyzed":{"type":"integer"},"contributions":{"type":"array"},
			"stats":{"type":"object"},"hint":{"type":"string"},"allTexts":{"type":"array","items":{"type":"string"}}},
			"anyOf":[{"required":["scope","summary","recentActivity"]},{"required":["totalAnalyzed","contributions"]},{"required":["stats","hint","allTexts","contributions"]}]}`},
	{"community_activity_summary", "Summarize recent activity across the communities you joined.",
		json.RawMessage(`{"type":"object","properties":{"cursor":{"type":"string"},"analysisType":{"type":"string","enum":["summary","detailed","semantic"],"default":"summary"},"limit":{"type":"number","default":20,"maximum":100},"daysBack":{"type":"number","default":30,"maximum":365},"types":{"type":"array","items":{"type":"string","enum":[]}}}}`),
		callCommunityActivity, false, `{"type":"object","required":["hasMore"],"properties":{"hasMore":{"type":"boolean"},"nextCursor":{"type":"string"},
			"userId":{"type":"string"},"totalSpaces":{"type":"integer"},"totalActivities":{"type":"integer"},
			"summary":{"type":"object"},"spaces":{"type":"array"},"hint":{"type":"string"},"recentActivities":{"type":"array"},"activitiesBySpace":{"type":"object"},
			"stats":{"type":"object"},"interpretation":{"type":"array"},"recentHighlights":{"type":"array"},"message":{"type":"string"}},
			"anyOf":[{"required":["message","hint"]},{"required":["userId","totalSpaces","summary","spaces","hint"]},
			{"required":["userId","totalSpaces","totalActivities","recentActivities","activitiesBySpace"]},{"required":["stats","interpretation","spaces","recentHighlights"]}]}`},
	{"navigate_templates", "Browse and inspect templates in readable innovation packs.",
		json.RawMessage(`{"type":"object","required":["action"],"properties":{"action":{"type":"string","enum":["list","search","details"]},"templateType":{"type":"string","enum":["space","callout","whiteboard","post","community-guidelines","classification"]},"searchQuery":{"type":"string"},"templateId":{"type":"string","format":"uuid"},"innovationPackId":{"type":"string","format":"uuid"},"outputMode":{"type":"string","enum":["summary","detailed","semantic"],"default":"summary"},"limit":{"type":"number","default":20,"maximum":50}}}`),
		callNavigateTemplates, false, `{"type":"object","properties":{"message":{"type":"string"},"hint":{"type":"string"},"totalTemplates":{"type":"integer"},
			"filter":{"type":["string","object"]},"summary":{"type":"object"},"innovationPacks":{"type":"array"},"templates":{"type":"array"},"stats":{"type":"object"},"interpretation":{"type":"array"},
			"byType":{"type":"object"},"packs":{"type":"array"},"id":{"type":"string"},"nameID":{"type":"string"},"type":{"type":"string"},"displayName":{"type":"string"},"content":{"type":"object"},"usage":{"type":"string"}},
			"anyOf":[{"required":["message","hint"]},{"required":["totalTemplates","innovationPacks","templates"]},{"required":["filter","summary","innovationPacks","templates"]},
			{"required":["stats","interpretation","byType","packs"]},{"required":["id","nameID","type","displayName","content","usage"]}]}`},
	{"analyze_audit_log", "Summarize platform audit activity or read one user's audit history.",
		json.RawMessage(`{"type":"object","required":["action"],"properties":{"action":{"type":"string","enum":["summary","user_history"]},"subjectUserId":{"type":"string","format":"uuid"},"category":{"type":"string"},"windowDays":{"type":"number","default":30,"maximum":365},"limit":{"type":"number","default":50,"maximum":200},"includeDetails":{"type":"boolean","default":false}}}`),
		callAnalyzeAudit, false, `{"type":"object","properties":{"window":{"type":"object"},"totals":{"type":"object"},"byCategory":{"type":"object"},"byOutcome":{"type":"object"},
			"byInitiatorRole":{"type":"object"},"timeline":{"type":"object"},"interpretation":{"type":"array"},"subjectUserId":{"type":"string"},"category":{"type":"string"},
			"returned":{"type":"integer"},"total":{"type":"integer"},"truncated":{"type":"boolean"},"entries":{"type":"array"}},
			"anyOf":[{"required":["window","totals","byCategory","byOutcome","byInitiatorRole","timeline","interpretation"]},{"required":["subjectUserId","category","returned","total","truncated","entries"]}]}`},
	{"create_whiteboard", "Create a blank or template-backed whiteboard response in a callout.",
		json.RawMessage(`{"type":"object","additionalProperties":false,"required":["calloutId","displayName"],"properties":{"calloutId":{"type":"string","format":"uuid"},"displayName":{"type":"string"},"fromTemplateId":{"type":"string","format":"uuid"}}}`),
		callCreateWhiteboard, true, mcpCreateOutput},
	{"create_whiteboard_in_space", "Create a callout and its blank or template-backed whiteboard in a space.",
		json.RawMessage(`{"type":"object","additionalProperties":false,"required":["spaceId","displayName"],"properties":{"spaceId":{"type":"string"},"displayName":{"type":"string","minLength":3},"fromTemplateId":{"type":"string","format":"uuid"}}}`),
		callCreateWhiteboardInSpace, true, mcpCreateOutput},
	{"import_whiteboard_scene", "Append an exported Excalidraw scene and its readable images to a live board.", json.RawMessage(whiteboardImportSchema), callImportWhiteboard, true, mcpEditOutput},
	{"search_content", "Find readable content by indexed text.", json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"limit":{"type":"number"}}}`),
		func(w http.ResponseWriter, _ context.Context, _ app.WhiteboardEditService, _ app.MCPResourceService, arguments json.RawMessage) *mcpResult {
			var input struct {
				Query string   `json:"query"`
				Limit *float64 `json:"limit"`
			}
			if _, err := app.DecodeStrictJSON(arguments, &input, "query", "limit"); err != nil || strings.TrimSpace(input.Query) == "" {
				return mcpToolFailure(w, "VALIDATION", "Set query to the words you want to find.")
			}
			return mcpToolFailure(w, "UNAVAILABLE", "Platform content search is unavailable. Use a tool that reads a known target.")
		}, false, `{"type":"object","description":"Indexed content search is temporarily unavailable.","not":{}}`},
}

func registerMCPTools(server *mcp.Server, p *mcpProtocol) {
	for index, tool := range mcpTools {
		p.tools[tool.Name] = index
		schema := tool.InputSchema
		if tool.Name == "community_activity_summary" {
			kinds, _ := json.Marshal(p.resources.ActivityKinds)
			schema = json.RawMessage(strings.Replace(string(schema), `"enum":[]`, `"enum":`+string(kinds), 1))
		}
		server.AddTool(&mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: schema,
			OutputSchema: json.RawMessage(tool.output), Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint: !tool.write, IdempotentHint: !tool.write, DestructiveHint: new(tool.Name == whiteboardTool),
			}},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcpResult, error) {
				return tool.call(ctx.Value(mcpExchangeKey{}).(*mcpAuthResponse).ResponseWriter, ctx, p.edit, p.resources, req.Params.Arguments), nil
			})
	}
}

func (p mcpProtocol) receive(next mcp.MethodHandler) mcp.MethodHandler {
	p.next = next
	return p.handle
}

func (p mcpProtocol) handle(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
	x := ctx.Value(mcpExchangeKey{}).(*mcpAuthResponse)
	// SDK callbacks run outside net/http's panic recovery.
	logger := app.RequestLogger(ctx)
	defer func() {
		if value := recover(); value != nil {
			result, err = nil, mcpWireError(x.ResponseWriter, jsonrpc.CodeInternalError, "", "MCP request failed")
			logger.Error("MCP handler panic", zap.String("type", fmt.Sprintf("%T", value)),
				zap.String("errorId", x.Header().Get(logging.ErrorHeader)), zap.ByteString("stack", debug.Stack()))
		}
	}()
	if err := x.request.Context().Err(); err != nil && method != "tools/call" {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(x.request.Context(), cancel)
	defer stop()

	switch call := req.(type) {
	case *mcp.CallToolRequest:
		return p.callTool(ctx, x, method, call)
	case *mcp.ListToolsRequest:
		return p.listTools(ctx, x, method, call)
	case *mcp.ReadResourceRequest:
		if !mcpHasScope(ctx, app.APIKeyScopeRead) {
			return nil, mcpWireError(x.ResponseWriter, -32003, "", "Use an API key with read scope to read a resource.")
		}
		ctx, err := p.bind(ctx, x)
		if err != nil {
			return nil, err
		}
		result, err := p.next(ctx, method, req)
		if wire, ok := errors.AsType[*jsonrpc.Error](err); ok && wire.Code == jsonrpc.CodeInvalidParams {
			return nil, mcpWireError(x.ResponseWriter, -32602, "", mcpResourceAddress)
		}
		return result, err
	default:
		return p.next(ctx, method, req)
	}
}

func (p mcpProtocol) listTools(ctx context.Context, x *mcpAuthResponse, method string, req *mcp.ListToolsRequest) (mcp.Result, error) {
	if !mcpHasScope(ctx, app.APIKeyScopeTools) {
		return &mcp.ListToolsResult{Tools: []*mcp.Tool{}}, nil
	}
	ctx, err := p.bind(ctx, x)
	if err != nil {
		return nil, err
	}
	result, err := p.next(ctx, method, req)
	if err != nil {
		return nil, err
	}
	list := result.(*mcp.ListToolsResult)
	names := make([]string, len(list.Tools))
	for i, tool := range list.Tools {
		names[i] = tool.Name
	}
	kind, selected, err := p.choices.ReadMCPChoice(ctx, names)
	if err != nil {
		return nil, mcpWireError(x.ResponseWriter, jsonrpc.CodeInternalError, "UNAVAILABLE", mcpReadRetry)
	}
	if kind == "assistant" {
		list.Tools = slices.DeleteFunc(list.Tools, func(tool *mcp.Tool) bool { return !slices.Contains(selected, tool.Name) })
	}
	slices.SortFunc(list.Tools, func(a, b *mcp.Tool) int { return cmp.Compare(p.tools[a.Name], p.tools[b.Name]) })
	return list, nil
}

func (p mcpProtocol) callTool(ctx context.Context, x *mcpAuthResponse, method string, call *mcp.CallToolRequest) (result mcp.Result, resultErr error) {
	w := x.ResponseWriter
	index, registered := p.tools[call.Params.Name]
	actor := app.ActorFrom(ctx)
	var entry *audit.Write
	if registered && mcpTools[index].write {
		entry = &audit.Write{Category: "mcp_agent_write", Action: call.Params.Name,
			CorrelationID: logging.CorrelationID(ctx), Outcome: audit.OutcomeRefused}
		ctx = context.WithValue(ctx, mcpAuditKey{}, entry)
		defer func(ctx context.Context) {
			if failure := p.finishWriteAudit(app.WithActor(ctx, actor), w, entry); failure != nil {
				result, resultErr = failure, nil
			}
		}(ctx)
	}
	if err := x.request.Context().Err(); err != nil {
		return nil, err
	}
	if !mcpHasScope(ctx, app.APIKeyScopeTools) {
		return mcpToolFailure(w, "FORBIDDEN", "Use an API key with tools scope to call a tool."), nil
	}
	if !registered {
		return nil, mcpWireError(w, -32602, "", "Call tools/list and use a listed name.")
	}
	bound, err := p.bind(ctx, x)
	if err != nil {
		return nil, err
	}
	ctx, actor = bound, app.ActorFrom(bound)
	kind, selected, err := p.choices.ReadMCPChoice(ctx, []string{call.Params.Name})
	if err != nil {
		if entry != nil {
			entry.Outcome = audit.OutcomeFailed
			return mcpToolFailure(w, "UNAVAILABLE", mcpWriteRetry), nil
		}
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry), nil
	}
	if entry != nil {
		entry.InitiatorRole = audit.InitiatorSelf
		if kind == "assistant" {
			entry.InitiatorRole = audit.InitiatorService
		}
	}
	if kind == "assistant" && len(selected) == 0 {
		return mcpToolFailure(w, "capability_disabled", "Enable this tool in the effective actor’s assistant capabilities, then try again."), nil
	}
	if entry != nil {
		entry.Outcome = audit.OutcomeFailed
	}
	return p.next(ctx, method, call)
}

func (p mcpProtocol) finishWriteAudit(ctx context.Context, w http.ResponseWriter, entry *audit.Write) *mcpResult {
	if !app.ActorFrom(ctx).Authentication.Authenticated || entry.Outcome == audit.OutcomeCommitted {
		return nil
	}
	err := p.resources.WriteAudit.Append(context.WithoutCancel(ctx), entry)
	if err == nil {
		return nil
	}
	app.RequestLogger(ctx).Error("MCP write audit failed", zap.Error(err))
	message := "The audit entry could not be recorded."
	if entry.Outcome == audit.OutcomeCompleted || entry.Outcome == audit.Outcome(app.WhiteboardEditIndeterminate) {
		message += " Check the target before submitting another write."
	}
	return mcpToolFailure(w, "UNAVAILABLE", message)
}

func (p mcpProtocol) bind(ctx context.Context, x *mcpAuthResponse) (context.Context, error) {
	subject, err := mcpActingSubject(x.request)
	if err != nil {
		return nil, mcpWireError(x.ResponseWriter, -32602, "", "Send one nonzero UUID in X-Alkemio-On-Behalf-Of.")
	}
	pair, err := app.ResolveActingIdentity(ctx, p.edit.Delegation, subject)
	if err == nil {
		ctx, err = app.ActAs(ctx, pair)
	}
	if err != nil {
		return nil, mcpWireError(x.ResponseWriter, -32003, "FORBIDDEN", "Select an actor you are allowed to act for.")
	}
	return ctx, nil
}

func mcpWireError(w http.ResponseWriter, wire int64, code, message string) *jsonrpc.Error {
	label := cmp.Or(code, "MCP_"+strconv.FormatInt(wire, 10))
	id := logging.ErrorID(w, label)
	if code != "" {
		message = mcpErrorText(code, message, id)
	}
	data, _ := json.Marshal(map[string]uuid.UUID{"errorId": id})
	return &jsonrpc.Error{Code: wire, Message: message, Data: data}
}

func mcpErrorText(code, message string, id uuid.UUID) string {
	return fmt.Sprintf("[%s] %s errorId=%s", code, message, id)
}

func mcpToolFailure(w http.ResponseWriter, code, message string) *mcpResult {
	return mcpText(mcpErrorText(code, message, logging.ErrorID(w, code)), true)
}

func mcpText(text string, failed bool) *mcpResult {
	return &mcpResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: failed}
}

func mcpJSONResult(w http.ResponseWriter, value any, failed bool, retry string) *mcpResult {
	body, err := json.Marshal(value)
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", retry)
	}
	result := mcpText(string(body), failed)
	result.StructuredContent = json.RawMessage(body)
	return result
}
