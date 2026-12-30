package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	collabadapter "github.com/alkem-io/server-go/internal/adapter/collab"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/logging"
)

type mcpTestBearer map[string]uuid.UUID

func (b mcpTestBearer) Verify(_ context.Context, token string) (middleware.BearerIdentity, error) {
	if id, ok := b[token]; ok {
		return middleware.BearerIdentity{ActorID: id}, nil
	}
	return middleware.BearerIdentity{}, app.ErrUnauthenticated
}

type mcpVerdict struct {
	credential.AccessReader
	calls        int
	actor, board uuid.UUID
	privilege    credential.Privilege
}

func (v *mcpVerdict) Decide(ctx context.Context, actor uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	v.calls++
	if len(targets) != 1 || len(privileges) != 1 {
		return nil, fmt.Errorf("expected a single target privilege, got %v %v", targets, privileges)
	}
	v.actor, v.board, v.privilege = actor, targets[0], privileges[0]
	return v.AccessReader.Decide(ctx, actor, targets, privileges)
}

func TestMCPWhiteboardAuthorizationAndForwarding(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	requestID := uuid.New()
	correlation := uuid.NewSHA1(uuid.NameSpaceURL, []byte("alkemio:request-id:"+requestID.String()))
	forwarded := make(chan app.WhiteboardEdit, 4)
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertForwardedEdit(t, w, r, f.whiteboard, correlation, forwarded)
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)

	access := &mcpVerdict{AccessReader: f.store.Credentials()}
	svc := app.WhiteboardEditService{
		Delegation: f.store,
		Guard:      &app.AuthzGuard{Access: access, Logger: logger},
		Editor:     collabadapter.NewWhiteboardEditor(peer.URL),
	}
	auth := middleware.AuthConfig{
		Bearer: mcpTestBearer{"writer": f.admin, "reader": f.member},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		},
	}
	router := chi.NewRouter()
	router.Handle(httpadapter.MCPRoute, httpadapter.MCP(auth, logger, svc, []string{"https://client.test"}, nil, app.MCPResourceService{WriteAudit: f.store.Audit()}, f.store))
	request := func(token, subject, method, params string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.MCPRoute,
			strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set(logging.RequestHeader, requestID.String())
		r.Header.Set("Origin", "https://client.test")
		if token != "" {
			r.Header.Set("Authorization", token)
		}
		if subject != "" {
			r.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	assertReference := func(reply *httptest.ResponseRecorder) uuid.UUID {
		t.Helper()
		id, err := uuid.Parse(reply.Header().Get(logging.ErrorHeader))
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, id)
		require.NotEqual(t, requestID, id)
		require.Contains(t, output.String(), `"errorId":"`+id.String()+`"`)
		lines := strings.Split(strings.TrimSpace(output.String()), "\n")
		require.Contains(t, lines[len(lines)-1], `"outcome":"error"`)
		return id
	}
	args := fmt.Sprintf(`{"name":"edit_whiteboard_elements","arguments":{"whiteboardId":%q,"operations":[{"op":"addShape","shape":"rectangle"}]}}`, f.whiteboard)
	for _, token := range []string{"", "Bearer unknown", "Bearer expired", "ApiKey test", "Bearer ak_test"} {
		reply := request(token, "", "tools/call", args)
		require.Equal(t, http.StatusUnauthorized, reply.Code, token)
		require.Equal(t, "Bearer", reply.Header().Get("WWW-Authenticate"))
		id := assertReference(reply)
		require.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"Sign in or send a valid MCP API key.","data":{"errorId":"`+id.String()+`"}}}`, reply.Body.String())
	}
	require.Zero(t, access.calls)
	require.Empty(t, forwarded)

	res := request("Bearer reader", "", "initialize", `{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}`)
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), `"protocolVersion":"2025-11-25"`)
	res = request("Bearer reader", "", "tools/list", "{}")
	require.Equal(t, http.StatusOK, res.Code)
	require.Empty(t, res.Header().Get(logging.ErrorHeader))
	var advertised struct {
		Result struct{ Tools []mountedMCPTool }
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &advertised))
	require.Len(t, advertised.Result.Tools, 11)
	require.Equal(t, "edit_whiteboard_elements", advertised.Result.Tools[0].Name)
	require.Equal(t, "analyze_whiteboard", advertised.Result.Tools[1].Name)
	require.Equal(t, "list_whiteboards", advertised.Result.Tools[2].Name)
	require.Equal(t, "analyze_contributions", advertised.Result.Tools[3].Name)
	require.Equal(t, "community_activity_summary", advertised.Result.Tools[4].Name)
	require.Equal(t, "navigate_templates", advertised.Result.Tools[5].Name)
	require.Equal(t, "analyze_audit_log", advertised.Result.Tools[6].Name)
	require.Equal(t, "create_whiteboard", advertised.Result.Tools[7].Name)
	require.Equal(t, "create_whiteboard_in_space", advertised.Result.Tools[8].Name)
	require.Equal(t, "import_whiteboard_scene", advertised.Result.Tools[9].Name)
	require.Equal(t, "search_content", advertised.Result.Tools[10].Name)
	for _, tool := range advertised.Result.Tools {
		readOnly := tool.Name != "edit_whiteboard_elements" && tool.Name != "create_whiteboard" &&
			tool.Name != "create_whiteboard_in_space" && tool.Name != "import_whiteboard_scene"
		require.Equal(t, readOnly, tool.Annotations.ReadOnlyHint, tool.Name)
		require.Equal(t, readOnly, tool.Annotations.IdempotentHint, tool.Name)
		require.Equal(t, new(tool.Name == "edit_whiteboard_elements"), tool.Annotations.DestructiveHint, tool.Name)
		mountedMCPOutput(t, advertised.Result.Tools, tool.Name)
	}
	require.Zero(t, access.calls)

	reader := app.WithActor(t.Context(), app.ActorContext{Requester: f.member, Effective: f.member})
	readAllowed, err := f.store.Credentials().HasPrivilege(reader, f.member, f.whiteboard, "READ")
	require.NoError(t, err)
	require.True(t, readAllowed)
	denied := request("Bearer reader", "", "tools/call", args)
	require.Equal(t, http.StatusOK, denied.Code)
	require.Contains(t, strings.ToLower(denied.Header().Get("Access-Control-Expose-Headers")), strings.ToLower(logging.ErrorHeader))
	deniedID := assertReference(denied)
	var tool struct {
		Result struct {
			Content           []struct{ Text string }
			IsError           bool
			StructuredContent json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(denied.Body.Bytes(), &tool))
	require.True(t, tool.Result.IsError)
	require.Len(t, tool.Result.Content, 1)
	require.Equal(t, "[FORBIDDEN] Choose a target you can edit and a source you can read. errorId="+deniedID.String(), tool.Result.Content[0].Text)
	unknown := request("Bearer reader", "", "unknown-method", `{}`)
	require.Equal(t, http.StatusBadRequest, unknown.Code)
	_ = assertReference(unknown)
	require.Contains(t, unknown.Body.String(), "unsupported")
	require.Equal(t, 1, access.calls)
	require.Equal(t, f.member, access.actor)
	require.Equal(t, f.whiteboard, access.board)
	require.Equal(t, credential.PrivilegeUpdateContent(), access.privilege)
	require.Empty(t, forwarded)

	require.Contains(t, request("Bearer reader", f.admin.String(), "tools/call", args).Body.String(), "FORBIDDEN")
	require.Equal(t, 1, access.calls, "failed act-as admission never checks the resource")
	require.Empty(t, forwarded)

	res = request("Bearer writer", "", "tools/call", args)
	require.Equal(t, http.StatusOK, res.Code)
	require.Empty(t, res.Header().Get(logging.ErrorHeader))
	require.Contains(t, res.Body.String(), "durable-success")
	tool.Result.IsError = false
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &tool))
	assertMCPStructuredResult(t, mountedMCPOutput(t, advertised.Result.Tools, "edit_whiteboard_elements"),
		tool.Result.Content[0].Text, tool.Result.StructuredContent)
	require.Equal(t, 2, access.calls)
	require.Equal(t, f.admin, access.actor)
	require.Len(t, forwarded, 1)
	edit := <-forwarded
	require.Equal(t, f.admin, edit.Actor)
	require.Len(t, edit.Operations, 1)
	require.Equal(t, "addShape", edit.Operations[0].Op)

	bad := strings.Replace(args, `"shape":"rectangle"`, `"shape":"rectangle","text":"wrong field"`, 1)
	require.Contains(t, request("Bearer writer", "", "tools/call", bad).Body.String(), "invalid")
	require.Equal(t, 2, access.calls)
	require.Empty(t, forwarded)
	missing := request("Bearer reader", "", "tools/call", strings.Replace(args, f.whiteboard.String(), uuid.NewString(), 1))
	missingID := assertReference(missing)
	require.NoError(t, json.Unmarshal(missing.Body.Bytes(), &tool))
	require.True(t, tool.Result.IsError)
	require.Equal(t, "[FORBIDDEN] Choose a target you can edit and a source you can read. errorId="+missingID.String(), tool.Result.Content[0].Text)
	require.Equal(t, 3, access.calls)
	require.Empty(t, forwarded)
	search := request("Bearer writer", "", "tools/call", `{"name":"search_content","arguments":{"query":"find readable boards"}}`)
	searchID := assertReference(search)
	require.NoError(t, json.Unmarshal(search.Body.Bytes(), &tool))
	require.True(t, tool.Result.IsError)
	require.Equal(t, "[UNAVAILABLE] Platform content search is unavailable. Use a tool that reads a known target. errorId="+searchID.String(), tool.Result.Content[0].Text)
	invalidSearch := request("Bearer writer", "", "tools/call", `{"name":"search_content","arguments":{"query":" "}}`)
	invalidSearchID := assertReference(invalidSearch)
	require.NoError(t, json.Unmarshal(invalidSearch.Body.Bytes(), &tool))
	require.True(t, tool.Result.IsError)
	require.Equal(t, "[VALIDATION] Set query to the words you want to find. errorId="+invalidSearchID.String(), tool.Result.Content[0].Text)
	requireMCPAudit(t, f, "edit_whiteboard_elements", &f.whiteboard, f.member, f.member, "self", "refused")
	requireMCPAudit(t, f, "edit_whiteboard_elements", nil, f.member, f.member, "", "refused")
	requireMCPAudit(t, f, "edit_whiteboard_elements", &f.whiteboard, f.admin, f.admin, "self", "completed")
	requireMCPAudit(t, f, "edit_whiteboard_elements", nil, f.admin, f.admin, "self", "invalid")
	var auditCount int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='mcp_agent_write' AND correlation_id=$1`, correlation).Scan(&auditCount))
	require.Equal(t, 5, auditCount, "discovery, read tools and unadmitted requests contribute no rows")

	blockMCPAudit(t, f)
	reply := request("Bearer writer", "", "tools/call", args)
	failureID := assertReference(reply)
	require.Contains(t, reply.Body.String(), "[UNAVAILABLE] The audit entry could not be recorded. Check the target before submitting another write. errorId="+failureID.String())
	require.Len(t, forwarded, 1, "the attempted Collab write was submitted once despite audit failure")
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='mcp_agent_write'`).Scan(&auditCount))
	require.Equal(t, 5, auditCount)
}

func assertForwardedEdit(t *testing.T, w http.ResponseWriter, r *http.Request, board, correlation uuid.UUID, forwarded chan<- app.WhiteboardEdit) {
	t.Helper()
	var edit app.WhiteboardEdit
	if r.ProtoMajor != 2 || r.Method != http.MethodPost || r.URL.Path != "/internal/whiteboards/"+board.String()+"/edit" ||
		r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get(logging.CorrelationHeader) != correlation.String() ||
		json.NewDecoder(r.Body).Decode(&edit) != nil {
		t.Error("unexpected private whiteboard request")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	forwarded <- edit
	if err := json.NewEncoder(w).Encode(app.WhiteboardEditResult{Outcome: app.WhiteboardEditSuccess}); err != nil {
		t.Error(err)
	}
}

func TestMCPWhiteboardPublicRouteAndLostCollabReply(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	var probeDisconnect atomic.Bool
	submitted, cancelled := make(chan struct{}, 1), make(chan struct{}, 1)
	private := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probeDisconnect.Load() {
			submitted <- struct{}{}
			select {
			case <-r.Context().Done():
				cancelled <- struct{}{}
			case <-time.After(4 * time.Second):
				t.Error("the private Collab request continued after the client disconnected")
			}
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	private.Config.Protocols = new(http.Protocols)
	private.Config.Protocols.SetUnencryptedHTTP2(true)
	private.Start()
	t.Cleanup(private.Close)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{
		Bearer: mcpTestBearer{"writer": f.admin},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		},
	}
	withoutCollab := mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	pingRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.MCPRoute,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	pingRequest.Header.Set("Authorization", "Bearer writer")
	pingRequest.Header.Set("Content-Type", "application/json")
	pingRequest.Header.Set("Accept", "application/json, text/event-stream")
	reply := httptest.NewRecorder()
	withoutCollab.ServeHTTP(reply, pingRequest)
	require.Equal(t, http.StatusOK, reply.Code)

	deps.cfg.DocumentOpen.CollabEditURL = private.URL
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(t.Context(), deps)
	require.NoError(t, err)
	probeDisconnect.Store(true)
	assertMCPSDKClients(t, router, f.whiteboard, submitted, cancelled)
	var disconnected int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='mcp_agent_write'
 AND action='edit_whiteboard_elements' AND subject_id=$1 AND initiator_id=$2 AND effective_actor_id=$2
 AND outcome='indeterminate-after-go' AND payload='{}'`, f.whiteboard, f.admin).Scan(&disconnected))
		assert.Equal(c, 3, disconnected, "one audit row per disconnected SDK client")
	}, 5*time.Second, 25*time.Millisecond)
	probeDisconnect.Store(false)
	req := func(method, body, origin, contentType, version, actor string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, httpadapter.MCPRoute, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer writer")
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", version)
		if actor != "" {
			r.Header.Set("X-Alkemio-On-Behalf-Of", actor)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	const jsonType = "application/json"
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	require.Equal(t, http.StatusOK, req(http.MethodPost, ping, "https://platform.test", jsonType, "", f.admin.String()).Code)
	require.Equal(t, http.StatusForbidden, req(http.MethodPost, ping, "https://outside.test", jsonType, "", f.admin.String()).Code)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		reply := req(method, "", "", jsonType, "", "")
		require.Equal(t, http.StatusMethodNotAllowed, reply.Code)
		require.Equal(t, http.MethodPost, reply.Header().Get("Allow"))
	}
	require.Equal(t, http.StatusUnsupportedMediaType, req(http.MethodPost, ping, "", "text/plain", "", "").Code)
	require.Equal(t, http.StatusBadRequest, req(http.MethodPost, ping, "", jsonType, "old", "").Code)
	require.Equal(t, http.StatusBadRequest, req(http.MethodPost, ping+ping, "", jsonType, "", "").Code)
	for _, version := range []string{"2025-06-18", "2025-11-25", "2026-07-28"} {
		for _, method := range []string{"prompts/list", "prompts/get", "logging/setLevel", "completion/complete",
			"resources/subscribe", "resources/unsubscribe", "subscriptions/listen"} {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":42,"method":%q,"params":{}}`, method)
			reply := req(http.MethodPost, body, "", jsonType, version, "")
			require.Equal(t, http.StatusOK, reply.Code)
			require.Contains(t, reply.Header().Get("Content-Type"), "application/json")
			assertMCPWireError(t, reply.Body.Bytes(), reply.Header(), jsonrpc.CodeMethodNotFound, "Method not found")
		}
	}
	require.Equal(t, http.StatusAccepted, req(http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", jsonType, "", "").Code)

	call := func(board uuid.UUID, ops string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit_whiteboard_elements","arguments":{"whiteboardId":%q,"operations":%s}}}`, board, ops)
	}
	for _, tc := range []struct {
		body, subject, expected string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, "", "2025-11-25"},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"unknown"}}`, "", "2025-11-25"},
		{`{"jsonrpc":"2.0","id":1,"method":"unknown"}`, "", "unsupported"},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":[]}`, "", "Check the arguments against this tool’s input schema, then submit again."},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"other"}}`, "", "Call tools/list and use a listed name."},
		{call(f.whiteboard, "[]"), "", "invalid"},
		{call(f.whiteboard, `[{"op":"addShape","shape":"rectangle"}]`), "invalid", "Send one nonzero UUID in X-Alkemio-On-Behalf-Of."},
		{call(f.whiteboard, `[{"op":"addShape","shape":null}]`), "", "invalid"},
		{call(f.whiteboard, `[{"op":"addShape","shape":"diamond","shape":"rectangle"}]`), "", "invalid"},
		{call(f.whiteboard, `[{"op":"remove","elementId":"board","extra":true}]`), "", "invalid"},
		{call(f.whiteboard, `[{"op":"bogus"}]`), "", "invalid"},
	} {
		reply := req(http.MethodPost, tc.body, "", jsonType, "", tc.subject)
		require.Contains(t, reply.Body.String(), tc.expected)
	}
	ops := `[{"op":"addText","text":"hello"},{"op":"connect","fromId":"a","toId":"b"},{"op":"setText","elementId":"c","text":"x"},{"op":"remove","elementId":"d"}]`
	wire := call(f.whiteboard, ops)
	indeterminate := req(http.MethodPost, wire, "", jsonType, "", f.admin.String()).Body.String()
	require.Contains(t, indeterminate, "indeterminate-after-go")
	require.Contains(t, indeterminate, "Read the target to check whether the change landed before submitting another write.")
	private.Close()
	indeterminate = req(http.MethodPost, wire, "", jsonType, "", f.admin.String()).Body.String()
	require.Contains(t, indeterminate, "indeterminate-after-go")
	require.Contains(t, indeterminate, "Read the target to check whether the change landed before submitting another write.")
}

type mcpChoiceTrace struct {
	fileFaults
	acting, choice, samples, sampleWidth, contributions, pages, audits atomic.Int32
	sampleAfter                                                        atomic.Pointer[uuid.UUID]
	sourceRows                                                         atomic.Int64 // rows the list candidate reads returned
}

type mcpSourceRowsKey struct{}

func (t *mcpChoiceTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if counted, _ := ctx.Value(mcpSourceRowsKey{}).(bool); counted {
		t.sourceRows.Add(data.CommandTag.RowsAffected())
	}
	t.fileFaults.TraceQueryEnd(ctx, conn, data)
}

func (t *mcpChoiceTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: ActingSubjectAttribution ") {
		t.acting.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: ReadMCPChoice ") {
		t.choice.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: ListMCPWhiteboardCandidates ") {
		t.samples.Add(1)
		t.sampleWidth.Store(data.Args[3].(int32))
		t.sampleAfter.Store(data.Args[1].(*uuid.UUID))
		ctx = context.WithValue(ctx, mcpSourceRowsKey{}, true)
	}
	if strings.HasPrefix(data.SQL, "-- name: ListMCPContributionCandidates ") {
		t.contributions.Add(1)
		ctx = context.WithValue(ctx, mcpSourceRowsKey{}, true)
	}
	if strings.HasPrefix(data.SQL, "-- name: ReadSubtreePage ") || strings.HasPrefix(data.SQL, "-- name: ReadKeyedFaces ") {
		t.pages.Add(1)
	}
	if strings.HasPrefix(data.SQL, "-- name: AuditEntriesPage ") {
		t.audits.Add(1)
	}
	return t.fileFaults.TraceQueryStart(ctx, conn, data)
}

func assertMCPSDKClients(t *testing.T, router http.Handler, board uuid.UUID, submitted, cancelled <-chan struct{}) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer writer")
		r.Host = "platform.test"
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	for _, version := range []string{"2025-06-18", "2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			client := mcp.NewClient(&mcp.Implementation{Name: "mounted-sdk-witness", Version: "1"}, nil)
			conn, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL + httpadapter.MCPRoute},
				&mcp.ClientSessionOptions{ProtocolVersion: version})
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			require.Equal(t, version, conn.InitializeResult().ProtocolVersion)
			tools, err := conn.ListTools(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, tools.Tools, 11)
			require.NotNil(t, tools.Tools[0].InputSchema)
			require.NotNil(t, tools.Tools[0].OutputSchema)
			result, err := conn.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_content", Arguments: map[string]string{"query": "synthetic"}})
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Nil(t, result.StructuredContent)
			require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "[UNAVAILABLE]")

			requestCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := conn.CallTool(requestCtx, &mcp.CallToolParams{
					Name:      "edit_whiteboard_elements",
					Arguments: map[string]any{"whiteboardId": board, "operations": []map[string]string{{"op": "addShape", "shape": "rectangle"}}},
				})
				done <- err
			}()
			select {
			case <-submitted:
				cancel()
			case <-time.After(4 * time.Second):
				t.Fatal("no private Collab request was submitted")
			}
			select {
			case <-cancelled:
			case <-time.After(4 * time.Second):
				t.Fatal("the private Collab request was not cancelled")
			}
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
	for method, expected := range map[string]string{"tools/call": "Check the arguments against this tool’s input schema, then submit again.", "resources/read": "Use an address from resources/list or resources/templates/list."} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+httpadapter.MCPRoute,
			strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":42,"method":%q,"params":[]}`, method)))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		reply, err := server.Client().Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(reply.Body)
		require.NoError(t, err)
		require.NoError(t, reply.Body.Close())
		require.Equal(t, http.StatusOK, reply.StatusCode)
		require.EqualValues(t, len(body), reply.ContentLength)
		assertMCPWireError(t, body, reply.Header, jsonrpc.CodeInvalidParams, expected)
	}

	for _, chunked := range []bool{false, true} {
		for _, size := range []int{256 << 10, (256 << 10) + 1} {
			const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.MCPRoute,
				strings.NewReader(ping+strings.Repeat(" ", size-len(ping))))
			r.Header.Set("Authorization", "Bearer writer")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if chunked {
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if size > 256<<10 {
				require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
				require.NotEmpty(t, w.Header().Get(logging.ErrorHeader))
			} else {
				require.Equal(t, http.StatusOK, w.Code)
			}
		}
	}
}

func assertMCPWireError(t *testing.T, body []byte, headers http.Header, code int64, message string) {
	t.Helper()
	decoded, err := jsonrpc.DecodeMessage(body)
	require.NoError(t, err)
	var failure *jsonrpc.Error
	require.ErrorAs(t, decoded.(*jsonrpc.Response).Error, &failure)
	require.Equal(t, code, failure.Code)
	require.Contains(t, failure.Message, message)
	id := headers.Get(logging.ErrorHeader)
	require.NotEmpty(t, id)
	require.JSONEq(t, `{"errorId":"`+id+`"}`, string(failure.Data))
}

func TestMCPAssistantChoiceUsesTheBoundEffectiveActor(t *testing.T) {
	t.Parallel()
	trace := &mcpChoiceTrace{}
	f := newDocumentFixture(t, trace)
	ctx := t.Context()
	assistant := createMCPAssistant(t, f)
	var choice uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT c.id FROM choice c JOIN choice_set s ON c.choice_set_id=s.id
 JOIN attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities'
 AND s.owner_entity_id IS NULL AND c.value='edit_whiteboard_elements'`).Scan(&choice))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.admin)
	require.NoError(t, err)
	setChoice := func(actor uuid.UUID, enabled bool) {
		t.Helper()
		if enabled {
			_, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id) VALUES($1,$2)`, actor, choice)
			require.NoError(t, err)
			return
		}
		_, err := f.pool.Exec(ctx, `DELETE FROM label WHERE entity_id=$1 AND value_id=$2`, actor, choice)
		require.NoError(t, err)
	}
	logged := logging.New(new(bytes.Buffer), "core", logging.Settings{})
	access := &mcpVerdict{AccessReader: f.store.Credentials()}
	forwarded := make(chan app.WhiteboardEdit, 2)
	private := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var edit app.WhiteboardEdit
		if json.NewDecoder(r.Body).Decode(&edit) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwarded <- edit
		if err := json.NewEncoder(w).Encode(app.WhiteboardEditResult{Outcome: app.WhiteboardEditSuccess}); err != nil {
			t.Error(err)
		}
	}))
	private.Config.Protocols = new(http.Protocols)
	private.Config.Protocols.SetUnencryptedHTTP2(true)
	private.Start()
	t.Cleanup(private.Close)
	edit := app.WhiteboardEditService{Delegation: f.store,
		Guard: &app.AuthzGuard{Access: access, Logger: logged}, Editor: collabadapter.NewWhiteboardEditor(private.URL)}
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	handler := httpadapter.MCP(auth, logged, edit, nil, nil, app.MCPResourceService{WriteAudit: f.store.Audit()}, f.store)
	beforeActing, beforeChoice := trace.acting.Load(), trace.choice.Load()
	unknown := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute,
		strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"missing-tool"}}`))
	unknown.Header.Set("Authorization", "Bearer assistant")
	unknown.Header.Set("Content-Type", "application/json")
	unknown.Header.Set("Accept", "application/json, text/event-stream")
	unknown.Header.Set("X-Alkemio-On-Behalf-Of", "invalid-acting-subject")
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, unknown)
	assertMCPWireError(t, refused.Body.Bytes(), refused.Header(), jsonrpc.CodeInvalidParams, "Call tools/list and use a listed name.")
	require.Equal(t, beforeActing, trace.acting.Load())
	require.Equal(t, beforeChoice, trace.choice.Load())

	call := func(subject *uuid.UUID, expected string) {
		t.Helper()
		beforeActing, beforeChoice := trace.acting.Load(), trace.choice.Load()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit_whiteboard_elements","arguments":{"whiteboardId":%q,"operations":[{"op":"addShape","shape":"rectangle"}]}}}`, f.whiteboard)
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer assistant")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if subject != nil {
			request.Header.Set("X-Alkemio-On-Behalf-Of", subject.String())
		}
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, request)
		require.Equal(t, http.StatusOK, reply.Code)
		require.Contains(t, reply.Body.String(), expected)
		require.Equal(t, beforeActing+1, trace.acting.Load())
		require.Equal(t, beforeChoice+1, trace.choice.Load())
	}
	assertDiscovery := func(subject string, names ...string) {
		t.Helper()
		beforeChoice := trace.choice.Load()
		tools := discoverMCPTools(t, handler, "assistant", subject)
		require.Len(t, tools, len(names))
		for i, name := range names {
			require.Equal(t, name, tools[i].Name)
		}
		require.Equal(t, beforeChoice+1, trace.choice.Load(), "one read for the list")
	}
	assertDiscovery("")
	call(nil, "capability_disabled")
	setChoice(assistant, true)
	assertDiscovery("", "edit_whiteboard_elements")
	assertDiscovery(f.admin.String())
	call(&f.admin, "capability_disabled") // the assistant's own choice does not activate the user's choice
	call(nil, "[FORBIDDEN] Choose a target you can edit and a source you can read.")
	require.Equal(t, 1, access.calls)
	require.Empty(t, forwarded)
	setChoice(assistant, false)
	setChoice(f.admin, true)
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,id FROM choice WHERE choice_set_id=(SELECT choice_set_id FROM choice WHERE id=$2) AND value='list_whiteboards'`, f.admin, choice)
	require.NoError(t, err)
	assertDiscovery(f.admin.String(), "edit_whiteboard_elements", "list_whiteboards")
	call(&f.admin, "durable-success") // the effective user's choice and document verdict both allow the call
	require.Equal(t, 2, access.calls)
	require.Len(t, forwarded, 1)
	require.Equal(t, f.admin, (<-forwarded).Actor)
	setChoice(f.admin, false)
	call(&f.admin, "capability_disabled")
	trace.fail.Store(new("ReadMCPChoice"))
	call(&f.admin, "[UNAVAILABLE] Check the target before retrying. Give support the error ID if you cannot confirm the write.")
	require.Equal(t, 2, access.calls)
}

func requireMCPAudit(t *testing.T, f *documentFixture, action string, subject *uuid.UUID, requester, effective uuid.UUID, role, outcome string) {
	t.Helper()
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry
 WHERE category='mcp_agent_write' AND action=$1 AND subject_id IS NOT DISTINCT FROM $2
 AND initiator_id=$3 AND effective_actor_id=$4 AND initiator_role=$5 AND outcome=$6
 AND correlation_id IS NOT NULL AND payload='{}'`, action, subject, requester, effective, role, outcome).Scan(&count))
	require.Equal(t, 1, count, "%s %s audit", action, outcome)
}

func blockMCPAudit(t *testing.T, f *documentFixture) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE audit_entry ADD CONSTRAINT fixture_mcp_audit_refused
 CHECK (category <> 'mcp_agent_write') NOT VALID`)
	require.NoError(t, err)
}
