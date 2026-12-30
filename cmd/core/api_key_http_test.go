package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const mintFixtureKey = `mutation($input:MintKeyInput!){mintApiKey(input:$input){key{id name description status scopes} plaintext}}`
const revokeFixtureKey = `mutation($id:UUID!){revokeApiKey(id:$id){id status}}`

type fixtureMCPKey struct {
	MintAPIKey struct {
		Key struct {
			ID           uuid.UUID
			Name, Status string
			Description  *string
			Scopes       []string
		}
		Plaintext string
	}
}

func mcpHandler(cfg *config.Config, auth middleware.AuthConfig, store *postgres.Store, services *app.Services, logger *zap.Logger) http.Handler {
	readConfig := func(ctx context.Context) (*app.ConfigDocument, error) {
		document, err := store.LoadPublicConfig(ctx)
		return &document, err
	}
	handler, err := mountMCP(context.Background(), cfg, auth, store, services, logger, readConfig)
	if err != nil {
		panic(err)
	}
	return handler
}

func TestMountMCPRefusesUnavailableActivityConfig(t *testing.T) {
	t.Parallel()
	missingConfig := errors.New("public configuration read failed")
	handler, err := mountMCP(t.Context(), nil, middleware.AuthConfig{}, nil, nil, nil,
		func(context.Context) (*app.ConfigDocument, error) { return nil, missingConfig })
	require.ErrorIs(t, err, missingConfig)
	require.Nil(t, handler)
}

type mountedMCPTool struct {
	Name         string
	OutputSchema *jsonschema.Schema
	Annotations  struct {
		ReadOnlyHint    bool
		DestructiveHint *bool
		IdempotentHint  bool
	}
}

func discoverMCPTools(t *testing.T, router http.Handler, token, subject string) []mountedMCPTool {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.MCPRoute,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer "+token)
	if subject != "" {
		request.Header.Set("X-Alkemio-On-Behalf-Of", subject)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var wire struct {
		Result struct{ Tools []mountedMCPTool }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &wire))
	require.Empty(t, response.Header().Get("X-Error-ID"), response.Body.String())
	require.NotNil(t, wire.Result.Tools)
	return wire.Result.Tools
}

func mountedMCPOutput(t *testing.T, tools []mountedMCPTool, name string) *jsonschema.Resolved {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			require.NotNil(t, tool.OutputSchema, name)
			require.Equal(t, "object", tool.OutputSchema.Type)
			resolved, err := tool.OutputSchema.Resolve(nil)
			require.NoError(t, err, name)
			return resolved
		}
	}
	t.Fatalf("tool %s was not published", name)
	return nil
}

func assertMCPStructuredResult(t *testing.T, schema *jsonschema.Resolved, text string, structured json.RawMessage) {
	t.Helper()
	require.JSONEq(t, text, string(structured))
	var value any
	require.NoError(t, json.Unmarshal(structured, &value))
	require.NoError(t, schema.Validate(value))
}

func TestMCPResourcesThroughPublicHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	var reads atomic.Int32
	var failScene atomic.Bool
	var scene atomic.Value
	scene.Store(`{"elements":[{"id":"live","type":"rectangle"}],"files":{"image":"https://example.test/asset"}}`)
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/whiteboards/"+f.whiteboard.String()+"/scene" || r.ProtoMajor != 2 {
			t.Error("unexpected private scene request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reads.Add(1)
		if failScene.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, err := w.Write([]byte(scene.Load().(string)))
		if err != nil {
			t.Error(err)
		}
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)
	deps := spacesRouterFixture(t)
	deps.cfg.DocumentOpen.CollabEditURL = peer.URL
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"resource-member": f.member, "resource-outsider": f.outsider},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	keys := make(map[uuid.UUID]string)
	keys[f.member] = "resource-member"
	for _, actor := range []uuid.UUID{f.admin, f.outsider} {
		var minted fixtureMCPKey
		require.Empty(t, f.call(t, actor, mintFixtureKey, map[string]any{"input": map[string]any{
			"actor": actor, "name": "Resource replay", "scopes": []string{"read"},
		}}, &minted))
		keys[actor] = minted.MintAPIKey.Plaintext
	}
	call := func(actor uuid.UUID, method, uri string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, strings.NewReader(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":%q,"params":{"uri":%q}}`, method, uri)))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Authorization", "Bearer "+keys[actor])
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, request)
		require.Equal(t, http.StatusOK, reply.Code)
		return reply
	}
	readAs := func(actor uuid.UUID, uri string) map[string]any {
		var wire struct {
			Result struct {
				Contents   []struct{ URI, Text string }
				CacheScope string
				TTLMs      *int
			}
		}
		reply := call(actor, "resources/read", uri)
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Contents, 1, reply.Body.String())
		require.Equal(t, "private", wire.Result.CacheScope)
		require.Equal(t, new(0), wire.Result.TTLMs)
		require.Equal(t, uri, wire.Result.Contents[0].URI)
		var value map[string]any
		require.NoError(t, json.Unmarshal([]byte(wire.Result.Contents[0].Text), &value))
		return value
	}
	read := func(uri string) map[string]any { return readAs(f.admin, uri) }
	discovery := call(f.admin, "resources/list", "").Body.String()
	for _, uri := range []string{"alkemio://spaces/{spaceId}", "alkemio://callouts/{calloutId}", "alkemio://whiteboards/{whiteboardId}", "alkemio://assistant/budget"} {
		require.Contains(t, discovery, uri)
	}
	_, err = f.pool.Exec(ctx, `SELECT create_space_graph($1,'child-'||n::text,'Fixture subspace',
 '{"allow_subspaces":false,"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)
 FROM generate_series(1,$3::int) n`, f.space, f.admin, app.SubspacesLimit+1)
	require.NoError(t, err)
	spaceURI := "alkemio://spaces/" + f.space.String()
	space := read(spaceURI)
	require.Equal(t, float64(app.SubspacesLimit+1), space["subspaceCount"])
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,id,'member' FROM entity WHERE parent_id=$2 AND handle='child-1'`, f.member, f.space)
	require.NoError(t, err)
	membersSpace := readAs(f.member, spaceURI)
	require.Equal(t, float64(1), membersSpace["subspaceCount"])
	require.Equal(t, "child-1", membersSpace["subspaces"].([]any)[0].(map[string]any)["nameID"])
	var calloutID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,settings)
 SELECT create_entity_with_profile('post',$1,'resource-callout','Fixture callout',NULL,NULL,$2),'text','text',$3::jsonb
 RETURNING id`, f.space, f.admin, `{"framing":{"selection":{"selectedIds":["withheld"]}}}`).Scan(&calloutID))
	_, err = f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,sort_order)
 SELECT create_entity_with_profile('post',$1,NULL,'Fixture contribution',NULL,NULL,$2),'text',n
 FROM generate_series(1,101) n`, calloutID, f.admin)
	require.NoError(t, err)
	callout := read("alkemio://callouts/" + calloutID.String())
	require.Equal(t, float64(101), callout["contributionCount"])
	require.NotContains(t, fmt.Sprint(callout), "withheld")
	require.Equal(t, "none", callout["framing"].(map[string]any)["type"])
	office := read("alkemio://callouts/" + f.officePost.String())
	require.Equal(t, "collabora_document", office["framing"].(map[string]any)["type"])
	memo := read("alkemio://callouts/" + f.memoPost.String())
	require.Equal(t, "memo", memo["framing"].(map[string]any)["type"])
	documents := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["excalidraw","richtext"]}`)
	response := seedDocumentPost(t, f, documents, `{}`)
	var responseBoard uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Response board',NULL,NULL,$2,'excalidraw'),'excalidraw','content'
 RETURNING id`, response, f.admin).Scan(&responseBoard))
	documentCallout := read("alkemio://callouts/" + documents.String())
	contributionSettings := documentCallout["settings"].(map[string]any)["contribution"].(map[string]any)
	require.Equal(t, []any{"whiteboard", "memo"}, contributionSettings["allowedTypes"])
	require.Contains(t, fmt.Sprint(documentCallout["contributions"]), "alkemio://whiteboards/"+responseBoard.String())
	var linkCallout uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH framing AS (
 INSERT INTO post(id,content_kind,response_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Reference callout',NULL,NULL,$2),'cta','link' RETURNING id
), reference AS (
 INSERT INTO link(owner_entity_id,role,uri)
 SELECT framing.id,attribute_type.id,'https://example.test/guide' FROM framing CROSS JOIN attribute_type
 WHERE namespace='core.link_role' AND name='cta'
) SELECT id FROM framing`, f.space, f.admin).Scan(&linkCallout))
	link := read("alkemio://callouts/" + linkCallout.String())
	require.Contains(t, fmt.Sprint(link["framing"]), "https://example.test/guide")
	require.Contains(t, call(f.outsider, "resources/read", "alkemio://spaces/"+f.space.String()).Body.String(), "[FORBIDDEN] Use an address or ID your current account can read.")
	require.Contains(t, call(f.outsider, "resources/read", "alkemio://callouts/"+calloutID.String()).Body.String(), "[FORBIDDEN] Use an address or ID your current account can read.")
	require.Contains(t, call(f.admin, "resources/read", "alkemio://spaces/no-id").Body.String(), "Use an address from resources/list or resources/templates/list.")
	boardURI := "alkemio://whiteboards/" + f.whiteboard.String()
	for _, denied := range []string{boardURI, "alkemio://whiteboards/" + uuid.NewString()} {
		reply := call(f.outsider, "resources/read", denied)
		require.Contains(t, reply.Body.String(), "[FORBIDDEN] Use an address or ID your current account can read. errorId=")
		require.NotEmpty(t, reply.Header().Get("X-Error-Id"))
	}
	require.Zero(t, reads.Load(), "a refused board does not enter the collaboration room")
	board := read(boardURI)
	require.Contains(t, fmt.Sprint(board["content"]), "live")
	require.Equal(t, f.admin.String(), board["createdBy"])
	t.Run("analyze the same private scene in five modes", func(t *testing.T) {
		var toolsKey fixtureMCPKey
		require.Empty(t, f.call(t, f.admin, mintFixtureKey, map[string]any{"input": map[string]any{
			"actor": f.admin, "name": "Analysis replay", "scopes": []string{"tools"},
		}}, &toolsKey))
		analyze := func(key string, params map[string]any) *httptest.ResponseRecorder {
			t.Helper()
			payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": "analyze_whiteboard", "arguments": params}})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, strings.NewReader(string(payload)))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Authorization", "Bearer "+key)
			reply := httptest.NewRecorder()
			router.ServeHTTP(reply, request)
			require.Equal(t, http.StatusOK, reply.Code)
			return reply
		}
		schema := mountedMCPOutput(t, discoverMCPTools(t, router, toolsKey.MintAPIKey.Plaintext, ""), "analyze_whiteboard")
		args := map[string]any{"whiteboardId": f.whiteboard}
		body := analyze(keys[f.admin], args).Body.String()
		require.Contains(t, body, "Use an API key with tools scope to call a tool.")
		require.Contains(t, analyze(keys[f.member], map[string]any{"whiteboardId": f.whiteboard, "analysisType": "bad"}).Body.String(), "[VALIDATION]")
		for _, denied := range []uuid.UUID{f.whiteboard, uuid.New()} {
			before := reads.Load()
			reply := analyze("resource-outsider", map[string]any{"whiteboardId": denied})
			require.Contains(t, reply.Body.String(), "[FORBIDDEN] Use an address or ID your current account can read.")
			require.NotEmpty(t, reply.Header().Get("X-Error-Id"))
			require.Equal(t, before, reads.Load())
		}
		scene.Store(`{"elements":[
 {"id":"shape-a","type":"rectangle","x":0,"y":0,"width":20,"height":10,"groupIds":["group-a"],"strokeColor":"#123456","backgroundColor":"#ffffff"},
 {"id":"text-a","type":"text","x":4,"y":3,"fontSize":18,"containerId":"shape-a","text":" A 🌱 ","groupIds":["group-a"]},
 {"id":"shape-b","type":"ellipse","x":500,"y":300,"width":25,"height":12},
 {"id":"arrow","type":"arrow","x":150,"y":70,"width":290,"height":170,"startBinding":{"elementId":"shape-a"},"endBinding":{"elementId":"shape-b"}},
 {"id":"image","type":"image","x":500,"y":307,"width":25}],"files":{"image":{"locator":"https://example.test/asset"}}}`)
		verify := func(mode string) map[string]any {
			t.Helper()
			if mode != "" {
				args["analysisType"] = mode
			}
			before := reads.Load()
			reply := analyze(toolsKey.MintAPIKey.Plaintext, args)
			var wire struct {
				Result struct {
					Content           []struct{ Text string }
					IsError           bool
					StructuredContent json.RawMessage
				}
			}
			require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &wire))
			require.False(t, wire.Result.IsError, reply.Body.String())
			assertMCPStructuredResult(t, schema, wire.Result.Content[0].Text, wire.Result.StructuredContent)
			require.Len(t, wire.Result.Content, 1)
			require.Equal(t, before+1, reads.Load(), "each report consumes one admitted scene")
			require.NotContains(t, wire.Result.Content[0].Text, "example.test/asset")
			var value map[string]any
			require.NoError(t, json.Unmarshal([]byte(wire.Result.Content[0].Text), &value))
			return value
		}
		faults.fail.Store(new("ReadMCPBoardMetadata"))
		summary := verify("")
		require.Equal(t, true, summary["hasContent"])
		require.Equal(t, float64(6), summary["statistics"].(map[string]any)["totalTextLength"])
		require.Equal(t, float64(1), summary["statistics"].(map[string]any)["imageCount"])
		elements := verify("elements")["elements"].([]any)
		require.Len(t, elements, 5)
		require.Equal(t, "shape-a", elements[1].(map[string]any)["containerId"])
		require.Equal(t, " A 🌱 ", verify("text")["allText"])
		structure := verify("structure")
		require.Equal(t, float64(525), structure["boundingBox"].(map[string]any)["width"])
		semantic := verify("semantic")
		require.Equal(t, []any{map[string]any{"fromId": "shape-a", "toId": "shape-b", "fromText": "A 🌱"}}, semantic["connections"])
		require.Equal(t, []any{"A 🌱"}, semantic["texts"])
		require.Equal(t, "possibly mind map or relationship diagram, contains images", semantic["hint"])
		require.Len(t, semantic["clusters"].([]any), 2)
		require.Equal(t, semantic, verify("semantic"))
		faults.fail.Store(nil)
		scene.Store(`{"elements":[],"files":{}}`)
		require.Nil(t, verify("structure")["boundingBox"])
		require.Equal(t, "visual collaboration artifact", verify("semantic")["hint"])
		failScene.Store(true)
		require.Contains(t, analyze(toolsKey.MintAPIKey.Plaintext, args).Body.String(), "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.")
		failScene.Store(false)
	})
	failScene.Store(true)
	reply := call(f.admin, "resources/read", boardURI)
	require.Contains(t, reply.Body.String(), "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID. errorId=")
	require.NotContains(t, reply.Body.String(), "contents")
	peer.Close()
	require.Contains(t, call(f.admin, "resources/read", boardURI).Body.String(), "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.")
	const budgetURI = "alkemio://assistant/budget"
	require.Nil(t, read(budgetURI)["tokensPerMonth"])
	_, err = f.pool.Exec(ctx, `WITH plan AS (INSERT INTO license_plan(name,scope) VALUES('Zero assistant budget','account') RETURNING id),
 capacity AS (INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'account-ai-assistant-tokens-month',0 FROM plan)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT plan.id,e.id FROM plan JOIN entity e ON e.parent_id=$1 AND e.entity_type='account'`, f.admin)
	require.NoError(t, err)
	require.Equal(t, float64(0), read(budgetURI)["tokensPerMonth"])
	_, err = f.pool.Exec(ctx, `UPDATE license_plan SET enabled=false WHERE name='Zero assistant budget'`)
	require.NoError(t, err)
	require.Nil(t, read(budgetURI)["tokensPerMonth"])
	for _, outage := range []struct{ query, uri string }{
		{"ReadPosts", "alkemio://callouts/" + calloutID.String()},
		{"ReadSubtreePage", "alkemio://spaces/" + f.space.String()},
		{"ReadSubtreePage", boardURI},
		{"ReadMCPBoardMetadata", boardURI},
		{"ReadActorAccounts", budgetURI},
	} {
		faults.fail.Store(&outage.query)
		reply := call(f.admin, "resources/read", outage.uri)
		require.Contains(t, reply.Body.String(), "[UNAVAILABLE]", outage.query)
		require.NotContains(t, reply.Body.String(), "contents", outage.query)
	}
	faults.fail.Store(nil)
}

func TestAPIKeysThroughPublicGraphQL(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	description := "Laptop integration"
	input := map[string]any{"actor": f.member, "name": " My MCP key ", "description": description, "scopes": []string{"tools", "read", "tools"}}
	var result fixtureMCPKey
	require.Empty(t, f.call(t, f.member, mintFixtureKey, map[string]any{"input": input}, &result))
	issued := result.MintAPIKey
	require.True(t, strings.HasPrefix(issued.Plaintext, app.APIKeyPrefix))
	require.Equal(t, "My MCP key", issued.Key.Name)
	require.Equal(t, &description, issued.Key.Description)
	require.Equal(t, []string{"tools", "read"}, issued.Key.Scopes)
	require.Equal(t, "ACTIVE", issued.Key.Status)
	var stored []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT key_hash FROM api_key WHERE id=$1`, issued.Key.ID).Scan(&stored))
	digest := sha256.Sum256([]byte(issued.Plaintext))
	require.True(t, string(stored) == string(digest[:]))
	own := f.graphql(t, ctx, f.member, `{viewer{apiKeys{id name description status scopes}}}`, nil)
	require.Contains(t, own.Body.String(), issued.Key.ID.String())
	require.False(t, strings.Contains(own.Body.String(), issued.Plaintext), "metadata does not expose a credential")
	var anonymous any
	require.Empty(t, f.call(t, entity.AnonymousActorID, `{viewer{apiKeys{id}}}`, nil, &anonymous))
	const adminList = `query($id:UUID!){node(id:$id){...on User{apiKeys{id}}}}`
	vars := map[string]any{"id": f.member}
	var ignored any
	require.NotEmpty(t, f.call(t, f.outsider, adminList, vars, &ignored))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	admin := f.graphql(t, ctx, f.admin, adminList, vars)
	require.Contains(t, admin.Body.String(), issued.Key.ID.String())

	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, revokeFixtureKey, map[string]any{"id": issued.Key.ID}, &ignored))
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, entity.AnonymousActorID, revokeFixtureKey, map[string]any{"id": issued.Key.ID}, &ignored))
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, revokeFixtureKey, map[string]any{"id": uuid.New()}, &ignored))
	require.Empty(t, f.call(t, f.admin, revokeFixtureKey, map[string]any{"id": issued.Key.ID}, &ignored))
	require.Empty(t, f.call(t, f.member, revokeFixtureKey, map[string]any{"id": issued.Key.ID}, &ignored))
	var audits int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='mcp_api_key' AND subject_id=$1`, f.member).Scan(&audits))
	require.Equal(t, 2, audits, "mint and first revoke are audited once each")
	invalid := map[string]any{"actor": f.member, "name": "Bad scope", "scopes": []string{"network"}}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, mintFixtureKey, map[string]any{"input": invalid}, &ignored))
	invalid["scopes"], invalid["expiresAt"] = []string{"read"}, time.Now().Add(-time.Hour)
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, mintFixtureKey, map[string]any{"input": invalid}, &ignored))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, mintFixtureKey, map[string]any{"input": input}, &ignored))
	_, err = f.pool.Exec(ctx, `INSERT INTO api_key(actor_id,name,key_hash,scopes)
 SELECT $1,'Counted fixture',sha256(convert_to(gen_random_uuid()::text,'UTF8')),ARRAY['read'] FROM generate_series(1,10)`, f.member)
	require.NoError(t, err)
	require.Equal(t, []string{"CONFLICT"}, f.call(t, f.member, mintFixtureKey, map[string]any{"input": input}, &ignored))
}

func TestAPIKeyMintRollsBackWhenAuditFails(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	input := map[string]any{"actor": f.member, "name": "Rollback fixture", "scopes": []string{"read"}}
	var existing fixtureMCPKey
	require.Empty(t, f.call(t, f.member, mintFixtureKey, map[string]any{"input": input}, &existing))
	_, err := f.pool.Exec(ctx, `ALTER TABLE audit_entry RENAME TO fixture_audit_unavailable`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(ctx), `ALTER TABLE fixture_audit_unavailable RENAME TO audit_entry`)
		require.NoError(t, err)
	})
	var ignored any
	require.NotEmpty(t, f.call(t, f.member, mintFixtureKey, map[string]any{"input": input}, &ignored))
	id := existing.MintAPIKey.Key.ID
	require.NotEmpty(t, f.call(t, f.member, revokeFixtureKey, map[string]any{"id": id}, &ignored))
	var keys int
	var active bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*),bool_and(id=$2 AND revoked_at IS NULL)
 FROM api_key WHERE actor_id=$1`, f.member, id).Scan(&keys, &active))
	require.Equal(t, 1, keys)
	require.True(t, active)
}

func createMCPAssistant(t *testing.T, f *documentFixture) uuid.UUID {
	t.Helper()
	assistant := uuid.New()
	handle := "fixture-virtual-assistant"
	bound := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	require.NoError(t, f.store.CreateAssistant(bound, bootstrap.Assistant{Entity: app.NewEntity{
		ID: assistant, Parent: entity.PlatformID, Author: f.coreActor, Type: "service_actor", Handle: &handle,
		Profile: app.CreationProfile{Name: "Fixture Assistant"},
	}}))
	return assistant
}

func TestAPIKeyAssistantMintUsesDeclaredActorGrant(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	assistant := createMCPAssistant(t, f)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'operations-admin'),($2,platform_id(),'support')`, f.admin, f.outsider)
	require.NoError(t, err)
	input := map[string]any{"actor": assistant, "name": "Assistant integration", "scopes": []string{"tools"}}
	var result fixtureMCPKey
	for _, refused := range []uuid.UUID{entity.AnonymousActorID, f.member, f.outsider} {
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, refused, mintFixtureKey, map[string]any{"input": input}, &result))
	}
	require.Empty(t, f.call(t, f.admin, mintFixtureKey, map[string]any{"input": input}, &result))
	require.NotEqual(t, uuid.Nil, result.MintAPIKey.Key.ID)
	require.Equal(t, []string{"CONFLICT"}, f.call(t, f.admin, mintFixtureKey, map[string]any{"input": input}, &result))
}

func TestAPIKeyMountedScopesAndUsage(t *testing.T) {
	// Serial: reserves a local port.
	f := newDocumentFixture(t)
	ctx := t.Context()
	forwarded := make(chan app.WhiteboardEdit, 4)
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var edit app.WhiteboardEdit
		if err := json.NewDecoder(r.Body).Decode(&edit); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwarded <- edit
		if err := json.NewEncoder(w).Encode(app.WhiteboardEditResult{Outcome: app.WhiteboardEditSuccess}); err != nil {
			t.Error(err)
		}
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)
	deps := spacesRouterFixture(t)
	deps.cfg.DocumentOpen.CollabEditURL = peer.URL
	deps.mcp = mcpHandler(deps.cfg, middleware.AuthConfig{}, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	mint := func(actor uuid.UUID, scope string) fixtureMCPKey {
		t.Helper()
		var key fixtureMCPKey
		input := map[string]any{"actor": actor, "scopes": []string{scope}, "name": "Native fixture"}
		require.Empty(t, f.call(t, actor, mintFixtureKey, map[string]any{"input": input}, &key))
		return key
	}
	readKey := mint(f.admin, app.APIKeyScopeRead)
	toolsKey := mint(f.admin, app.APIKeyScopeTools)
	unrelated := mint(f.outsider, app.APIKeyScopeTools)
	const imported = "mcp_imported_disposable_fixture"
	hash := sha256.Sum256([]byte(imported))
	var importedID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO api_key(actor_id,name,key_hash,scopes)
 VALUES($1,'Imported fixture',$2,ARRAY['read']) RETURNING id`, f.outsider, hash[:]).Scan(&importedID))
	call := func(key, method, params string, bearer bool, extra ...func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
		req.RemoteAddr = "192.0.2.7:12345"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if bearer {
			req.Header.Set("Authorization", "Bearer "+key)
		} else {
			req.Header.Set("X-MCP-API-Key", key)
		}
		for _, apply := range extra {
			apply(req)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	resource := fmt.Sprintf(`{"uri":"alkemio://spaces/%s"}`, f.space)
	tool := fmt.Sprintf(`{"name":"edit_whiteboard_elements","arguments":{"whiteboardId":%q,"operations":[{"op":"addShape","shape":"rectangle"}]}}`, f.whiteboard)
	assertOK := func(key, method, params, expected string, bearer bool) {
		t.Helper()
		reply := call(key, method, params, bearer)
		require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		require.Contains(t, reply.Body.String(), expected)
	}
	assertOK(readKey.MintAPIKey.Plaintext, "resources/read", resource, "\"contents\"", false)
	assertOK(readKey.MintAPIKey.Plaintext, "resources/list", "{}", "\"alkemio://spaces/{spaceId}\"", false)
	assertOK(readKey.MintAPIKey.Plaintext, "resources/read", "[]", "Use an address from resources/list or resources/templates/list.", false)
	assertOK(readKey.MintAPIKey.Plaintext, "resources/read", `{"uri":"https://example.test/other"}`, "Use an address from resources/list or resources/templates/list.", false)
	readScope := call(toolsKey.MintAPIKey.Plaintext, "resources/read", resource, true)
	require.Equal(t, http.StatusOK, readScope.Code)
	assertMCPWireError(t, readScope.Body.Bytes(), readScope.Header(), -32003, "Use an API key with read scope to read a resource.")
	assertOK(readKey.MintAPIKey.Plaintext, "tools/call", tool, "Use an API key with tools scope to call a tool.", true)
	assertOK(imported, "resources/read", resource, "Use an address or ID your current account can read.", false)
	for subject, message := range map[string]string{
		"invalid-actor":  "Send one nonzero UUID in X-Alkemio-On-Behalf-Of.",
		f.admin.String(): "Select an actor you are allowed to act for.",
	} {
		result := call(imported, "resources/read", resource, false, func(req *http.Request) {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		})
		require.Equal(t, http.StatusOK, result.Code)
		require.Contains(t, result.Body.String(), message)
	}
	assertOK(unrelated.MintAPIKey.Plaintext, "tools/call", tool, "[FORBIDDEN] Choose a target you can edit and a source you can read.", false)
	require.Empty(t, forwarded)
	assertOK(toolsKey.MintAPIKey.Plaintext, "tools/call", tool, "durable-success", true)
	require.Len(t, forwarded, 1)
	require.Equal(t, f.admin, (<-forwarded).Actor)
	var used bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT last_used_at IS NOT NULL AND host(last_used_from_ip)='192.0.2.7' FROM api_key WHERE id=$1`, importedID).Scan(&used))
	require.True(t, used)
	var metadata struct {
		Viewer struct {
			APIKeys []struct {
				ID             uuid.UUID
				LastUsedAt     time.Time
				LastUsedFromIP string
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `{viewer{apiKeys{id lastUsedAt lastUsedFromIp}}}`, nil, &metadata))
	require.Len(t, metadata.Viewer.APIKeys, 2)
	for _, usedKey := range metadata.Viewer.APIKeys {
		require.False(t, usedKey.LastUsedAt.IsZero())
		require.Equal(t, "192.0.2.7", usedKey.LastUsedFromIP)
	}
	conflicting := call(readKey.MintAPIKey.Plaintext, "ping", "{}", true, func(req *http.Request) {
		req.Header.Add("Authorization", "Bearer "+toolsKey.MintAPIKey.Plaintext)
	})
	require.Equal(t, http.StatusUnauthorized, conflicting.Code)
	conflicting = call(readKey.MintAPIKey.Plaintext, "ping", "{}", false, func(req *http.Request) {
		req.Header.Add("X-MCP-API-Key", toolsKey.MintAPIKey.Plaintext)
	})
	require.Equal(t, http.StatusUnauthorized, conflicting.Code)
	require.Equal(t, http.StatusUnauthorized, call("", "ping", "{}", false).Code)
	var ignored any
	require.Empty(t, f.call(t, f.admin, revokeFixtureKey, map[string]any{"id": toolsKey.MintAPIKey.Key.ID}, &ignored))
	_, err = f.pool.Exec(ctx, `UPDATE api_key SET expires_at=now()-interval '1 second' WHERE id=$1`, readKey.MintAPIKey.Key.ID)
	require.NoError(t, err)
	var expired any
	require.Empty(t, f.call(t, f.admin, `{viewer{apiKeys{id status}}}`, nil, &expired))
	require.Contains(t, fmt.Sprint(expired), "EXPIRED")
	for _, key := range []string{readKey.MintAPIKey.Plaintext, toolsKey.MintAPIKey.Plaintext, "mcp_unknown_fixture"} {
		reply := call(key, "ping", "{}", true)
		require.Equal(t, http.StatusUnauthorized, reply.Code, reply.Body.String())
		require.Equal(t, "Bearer", reply.Header().Get("WWW-Authenticate"))
		require.Contains(t, reply.Body.String(), "-32001")
		require.Empty(t, reply.Header().Get("Set-Cookie"))
	}
	t.Run("revoked between lookup and use", func(t *testing.T) {
		racing := mint(f.admin, app.APIKeyScopeRead)
		service := f.services.APIKeys
		lookup := service.Lookup
		defer func() { service.Lookup = lookup }()
		service.Lookup = func(ctx context.Context, hash [32]byte) (app.LiveAPIKey, error) {
			key, err := lookup(ctx, hash)
			if err == nil {
				_, err = f.pool.Exec(ctx, `UPDATE api_key SET revoked_at=now() WHERE id=$1`, key.ID)
			}
			return key, err
		}
		reply := call(racing.MintAPIKey.Plaintext, "ping", "{}", true)
		require.Equal(t, http.StatusUnauthorized, reply.Code)
		var unused bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT last_used_at IS NULL FROM api_key WHERE id=$1`, racing.MintAPIKey.Key.ID).Scan(&unused))
		require.True(t, unused)
	})
	t.Run("credential store unavailable", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, `ALTER TABLE api_key RENAME TO fixture_api_keys_unavailable`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := f.pool.Exec(context.WithoutCancel(ctx), `ALTER TABLE fixture_api_keys_unavailable RENAME TO api_key`)
			require.NoError(t, err)
		})
		reply := call(imported, "ping", "{}", false)
		require.Equal(t, http.StatusServiceUnavailable, reply.Code)
		require.Equal(t, "5", reply.Header().Get("Retry-After"))
		require.Empty(t, reply.Header().Get("Set-Cookie"))
	})
}

func TestMCPListWhiteboardsOverHTTP(t *testing.T) {
	t.Parallel()
	faults := &mcpChoiceTrace{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	callout := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["excalidraw"]}`)
	contribution := seedDocumentPost(t, f, callout, `{}`)
	addBoard := func(parent, creator uuid.UUID, name, teaser string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,$2,$2,NULL,$3,$4,'excalidraw'),'excalidraw','content'
 RETURNING id`, parent, name, teaser, creator).Scan(&id))
		return id
	}
	teaser := strings.Repeat("🌱", 100)
	framed := addBoard(callout, f.admin, "a-framed-board", teaser+" description")
	contributed := addBoard(contribution, f.member, "z-contributed-board", "")
	_, err := f.pool.Exec(ctx, `UPDATE entity SET handle='standalone-board',updated_at=now() WHERE id=$1`, f.whiteboard)
	require.NoError(t, err)
	assistant := createMCPAssistant(t, f)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON c.choice_set_id=s.id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='list_whiteboards'`, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at=CASE WHEN id=$1 THEN timestamptz '2025-01-01' ELSE now()+interval '1 day' END
 WHERE id=ANY($2::uuid[])`, framed, []uuid.UUID{framed, contributed})
	require.NoError(t, err)
	deps := spacesRouterFixture(t)
	deps.cfg.Identity.PublicBaseURL = "https://client.test"
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"list-member": f.member, "list-admin": f.admin, "list-outsider": f.outsider, "list-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	published := discoverMCPTools(t, router, "list-member", "")
	schema := mountedMCPOutput(t, published, "list_whiteboards")
	invoke := func(token, args, subject string) (string, bool) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_whiteboards"`+args+`}}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if subject != "" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var wire struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Content, 1, res.Body.String())
		if !wire.Result.IsError {
			assertMCPStructuredResult(t, schema, wire.Result.Content[0].Text, wire.Result.StructuredContent)
		}
		return wire.Result.Content[0].Text, wire.Result.IsError
	}
	type row struct {
		ID, CreatedBy            uuid.UUID
		Name, Description, URL   string
		Context                  map[string]uuid.UUID
		IsMyContribution         bool
		UpdatedDate, CreatedDate time.Time
	}
	list := func(token, args string, subjects ...uuid.UUID) ([]row, bool) {
		t.Helper()
		beforeSamples, beforePages := faults.samples.Load(), faults.pages.Load()
		var subject string
		if len(subjects) != 0 {
			subject = subjects[0].String()
		}
		text, failed := invoke(token, args, subject)
		require.False(t, failed, text)
		var payload struct {
			Whiteboards []row
			Summary     struct {
				UserID     uuid.UUID
				TotalFound int
				HasMore    bool
			}
		}
		require.NoError(t, json.Unmarshal([]byte(text), &payload))
		require.NotNil(t, payload.Whiteboards)
		require.Len(t, payload.Whiteboards, payload.Summary.TotalFound)
		expected := f.member
		if token == "list-outsider" {
			expected = f.outsider
		}
		require.Equal(t, expected, payload.Summary.UserID)
		require.Equal(t, beforeSamples+1, faults.samples.Load())
		pageCount := int32(1)
		if len(payload.Whiteboards) == 0 && token == "list-outsider" && strings.Contains(args, "my_contributions") {
			pageCount = 0
		}
		require.Equal(t, beforePages+pageCount, faults.pages.Load())
		return payload.Whiteboards, payload.Summary.HasMore
	}
	recent, more := list("list-member", "")
	require.EqualValues(t, 22, faults.sampleWidth.Load(), "20 rows, the readable row after them and one raw lookahead")
	require.False(t, more)
	require.GreaterOrEqual(t, len(recent), 2)
	require.Equal(t, contributed, recent[0].ID)
	require.Equal(t, f.member, recent[0].CreatedBy)
	require.True(t, recent[0].IsMyContribution)
	require.Equal(t, map[string]uuid.UUID{"calloutId": callout}, recent[0].Context)
	require.False(t, recent[0].UpdatedDate.IsZero())
	require.False(t, recent[0].CreatedDate.IsZero())
	for _, item := range recent {
		require.NotEqual(t, f.office, item.ID)
		if item.ID == f.whiteboard {
			require.True(t, strings.HasPrefix(item.URL, "https://client.test/"), item.URL)
			require.True(t, strings.HasSuffix(item.URL, "/whiteboards/standalone-board"), item.URL)
		}
	}
	oldest, more := list("list-member", `,"arguments":{"sortBy":"oldest","limit":1}`)
	require.Len(t, oldest, 1)
	require.True(t, more)
	require.Equal(t, framed, oldest[0].ID)
	require.Equal(t, "a-framed-board", oldest[0].Name)
	require.Equal(t, teaser+"…", oldest[0].Description)
	require.Equal(t, map[string]uuid.UUID{"calloutId": callout}, oldest[0].Context)
	require.False(t, oldest[0].IsMyContribution)
	named, _ := list("list-member", `,"arguments":{"sortBy":"name"}`)
	positions := make(map[uuid.UUID]int, len(named))
	for i, item := range named {
		positions[item.ID] = i
	}
	require.Contains(t, positions, framed)
	require.Contains(t, positions, contributed)
	require.Less(t, positions[framed], positions[contributed])
	own, more := list("list-member", `,"arguments":{"filter":"my_contributions","limit":999,"sortBy":"name"}`)
	require.Len(t, own, 1)
	require.Equal(t, contributed, own[0].ID)
	require.False(t, more)
	delegated, _ := list("list-assistant", `,"arguments":{"filter":"my_contributions"}`, f.member)
	require.Equal(t, own, delegated)
	message, denied := invoke("list-assistant", "", "")
	require.True(t, denied)
	require.Contains(t, message, "[capability_disabled] Enable this tool in the effective actor’s assistant capabilities, then try again. errorId=")
	var key fixtureMCPKey
	require.Empty(t, f.call(t, f.member, mintFixtureKey, map[string]any{"input": map[string]any{
		"actor": f.member, "name": "Read only listing witness", "scopes": []string{"read"},
	}}, &key))
	beforeChoice := faults.choice.Load()
	require.Empty(t, discoverMCPTools(t, router, key.MintAPIKey.Plaintext, ""))
	require.Equal(t, beforeChoice, faults.choice.Load(), "read-only discovery skips the tool choice read")
	message, denied = invoke(key.MintAPIKey.Plaintext, "", "")
	require.True(t, denied)
	require.Contains(t, message, "Use an API key with tools scope to call a tool.")
	outside, _ := list("list-outsider", `,"arguments":{"sortBy":"name"}`)
	for _, item := range outside {
		require.NotContains(t, []uuid.UUID{framed, contributed, f.whiteboard}, item.ID)
	}
	for _, args := range []string{`,"arguments":{"sortBy":"bad"}`, `,"arguments":{"filter":"bad"}`, `,"arguments":{"wrong":1}`,
		`,"arguments":{"limit":0}`, `,"arguments":{"limit":-1}`} {
		message, failed := invoke("list-member", args, "")
		require.True(t, failed)
		require.Contains(t, message, "[VALIDATION]", "a size below one is invalid")
	}
	for _, query := range []string{"ListMCPWhiteboardCandidates", "ReadKeyedFaces"} {
		faults.fail.Store(&query)
		message, failed := invoke("list-member", "", "")
		require.True(t, failed)
		require.Contains(t, message, "[UNAVAILABLE]")
		faults.fail.Store(nil)
	}
	empty, more := list("list-outsider", `,"arguments":{"filter":"my_contributions"}`)
	require.Empty(t, empty)
	require.False(t, more)

	var privateResponse uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Private callout response',NULL,NULL,$2),'document' RETURNING id`,
		callout, f.outsider).Scan(&privateResponse))
	outsideBoard := addBoard(privateResponse, f.outsider, "outside-response-board", "")
	beforePages := faults.pages.Load()
	mine, _ := list("list-outsider", `,"arguments":{"filter":"my_contributions","sortBy":"recent"}`)
	require.Len(t, mine, 1)
	require.Equal(t, outsideBoard, mine[0].ID)
	require.Equal(t, beforePages+1, faults.pages.Load(), "the masked ancestor leaves the admitted board on the hydrated page")
	require.Empty(t, mine[0].Context, "a readable response does not disclose its inaccessible callout")
	require.Empty(t, mine[0].URL)

	assertMCPWhiteboardContinuation(t, f, faults, callout, contributed, outsideBoard, invoke)
}

func assertMCPWhiteboardContinuation(t *testing.T, f *documentFixture, faults *mcpChoiceTrace, callout, contributed, outsideBoard uuid.UUID,
	invoke func(token, args, subject string) (string, bool)) {
	t.Helper()
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE entity SET updated_at='2025-01-02' WHERE id=ANY($1)`, []uuid.UUID{contributed, f.whiteboard})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `DELETE FROM profile WHERE entity_id=$1`, f.whiteboard)
	require.NoError(t, err)
	type row struct {
		ID                     uuid.UUID
		Name, Description, URL string
		Context                map[string]uuid.UUID
	}
	readPage := func(token, sort, cursor string, size int) ([]row, string) {
		t.Helper()
		args := map[string]any{"sortBy": sort, "limit": size}
		if cursor != "" {
			args["cursor"] = cursor
		}
		encoded, err := json.Marshal(args)
		require.NoError(t, err)
		message, failed := invoke(token, `,"arguments":`+string(encoded), "")
		require.False(t, failed, message)
		var payload struct {
			Whiteboards []row
			NextCursor  string
			Summary     struct{ HasMore bool }
		}
		require.NoError(t, json.Unmarshal([]byte(message), &payload))
		require.Equal(t, payload.NextCursor != "", payload.Summary.HasMore)
		return payload.Whiteboards, payload.NextCursor
	}
	for _, sort := range []string{"recent", "oldest", "name"} {
		want, end := readPage("list-member", sort, "", 100)
		require.Empty(t, end)
		if sort == "name" {
			require.Equal(t, f.whiteboard, want[len(want)-1].ID, "null names follow named boards")
		}
		var cursor string
		for _, expected := range want {
			page, next := readPage("list-member", sort, cursor, 1)
			require.Equal(t, []row{expected}, page)
			cursor = next
		}
		require.Empty(t, cursor)
	}
	admin, end := readPage("list-admin", "recent", "", 100)
	require.Empty(t, end)
	require.Greater(t, len(admin), 1)
	for _, size := range []int{5000, math.MaxInt32 + 1} {
		wide, end := readPage("list-admin", "recent", "", size)
		require.Equal(t, admin, wide, "a limit above the page maximum is served, never refused (#237)")
		require.Empty(t, end)
	}
	adminFirst, next := readPage("list-admin", "recent", "", 1)
	require.Equal(t, admin[:1], adminFirst)
	require.NotEmpty(t, next)
	adminTail, end := readPage("list-admin", "recent", next, 100)
	require.Equal(t, admin[1:], adminTail)
	require.Empty(t, end)
	first, anchor := readPage("list-member", "name", "", 1)
	require.NotEmpty(t, anchor)
	args := fmt.Sprintf(`,"arguments":{"sortBy":"name","cursor":%q,"limit":1}`, anchor)
	message, denied := invoke("list-outsider", args, "")
	require.True(t, denied)
	require.Contains(t, message, "[VALIDATION]")
	_, err = f.pool.Exec(ctx, `DELETE FROM document WHERE id=$1`, first[0].ID)
	require.NoError(t, err)
	message, denied = invoke("list-member", args, "")
	require.True(t, denied)
	require.Contains(t, message, "[VALIDATION]")

	// 715 boards the outsider cannot read come first and three more sit between his two readable boards: the read goes on in
	// rounds that decide 101, 202, 404 and 808 boards (the page and the readable row after it, then doubled) until it has
	// them or the boards end, and gives no continuation when only boards he cannot read follow (#237)
	_, err = f.pool.Exec(ctx, `WITH withheld AS (
 INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,'sparse-board-'||n,'Sparse fixture',NULL,NULL,$2,'excalidraw'),'excalidraw','content'
 FROM generate_series(1,718) n RETURNING id
 ) SELECT count(*) FROM withheld`, callout, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at='2050-01-01' WHERE handle LIKE 'sparse-board-%'`)
	require.NoError(t, err)
	var withheld uuid.UUID // the last of the three between, where the continuation resumes
	require.NoError(t, f.pool.QueryRow(ctx, `WITH between AS (
 UPDATE entity SET updated_at=(SELECT p.updated_at+(o.updated_at-p.updated_at)/2 FROM entity p,entity o WHERE p.id=$1 AND o.id=$2)
 WHERE id IN (SELECT id FROM entity WHERE handle LIKE 'sparse-board-%' ORDER BY id LIMIT 3) RETURNING id
 ) SELECT id FROM between ORDER BY id DESC LIMIT 1`, f.publicBoard, outsideBoard).Scan(&withheld))
	beforeSamples, beforePages, beforeRows := faults.samples.Load(), faults.pages.Load(), faults.sourceRows.Load()
	both, end := readPage("list-outsider", "recent", "", 100)
	require.Equal(t, []uuid.UUID{outsideBoard, f.publicBoard}, []uuid.UUID{both[0].ID, both[1].ID})
	require.Len(t, both, 2)
	require.Empty(t, end, "only boards the outsider cannot read follow")
	require.Equal(t, beforeSamples+4, faults.samples.Load())
	require.EqualValues(t, 809, faults.sampleWidth.Load())
	require.Equal(t, beforePages+1, faults.pages.Load(), "faces are read for the page only")
	var boards int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM document WHERE doc_type='excalidraw'`).Scan(&boards))
	rows := faults.sourceRows.Load() - beforeRows
	require.LessOrEqual(t, rows, boards+3, "each round reads on after the last board decided: a board is read once, a lookahead twice")
	t.Logf("list_whiteboards limit 100, 715 unreadable boards first: 4 rounds, %d candidate rows of %d boards, 2 served", rows, boards)
	first, anchor = readPage("list-outsider", "recent", "", 1)
	require.Equal(t, outsideBoard, first[0].ID)
	require.NotEmpty(t, anchor, "a readable board follows")
	sealed, err := base64.RawURLEncoding.DecodeString(anchor)
	require.NoError(t, err)
	require.False(t, json.Valid(sealed))
	for _, id := range []uuid.UUID{outsideBoard, withheld} {
		require.False(t, bytes.Contains(sealed, id[:]))
		require.False(t, bytes.Contains(sealed, []byte(id.String())))
		require.NotContains(t, anchor, base64.RawURLEncoding.EncodeToString([]byte(id.String())))
	}
	sealed[len(sealed)-1] ^= 0x80
	for _, broken := range [][]byte{sealed, sealed[:8]} {
		args := fmt.Sprintf(`,"arguments":{"sortBy":"recent","cursor":%q}`, base64.RawURLEncoding.EncodeToString(broken))
		message, denied := invoke("list-outsider", args, "")
		require.True(t, denied)
		require.Contains(t, message, "[VALIDATION]")
	}
	beforeSamples = faults.samples.Load()
	tail, end := readPage("list-outsider", "recent", anchor, 100)
	require.Equal(t, beforeSamples+1, faults.samples.Load())
	require.NotNil(t, faults.sampleAfter.Load())
	require.Equal(t, outsideBoard, *faults.sampleAfter.Load(), "the continuation resumes after the last served board, never a withheld one")
	require.Equal(t, []row{both[1]}, tail, "the withheld boards between are read again and skipped again")
	require.Empty(t, end)
	// a hidden head, a hidden gap and a hidden tail: every readable board once, in order, and no continuation after it
	assertMCPServedCursors(t, []uuid.UUID{outsideBoard, f.publicBoard}, []int{1, 2, 100}, func(size int, cursor string) ([]uuid.UUID, string) {
		page, next := readPage("list-outsider", "recent", cursor, size)
		ids := make([]uuid.UUID, len(page))
		for i, board := range page {
			ids[i] = board.ID
		}
		return ids, next
	}, promoteMCPEntity(t, f))
}

// assertMCPServedCursors is graphql's assertServedCursors for the MCP tools, whose continuation is an opaque token in a tool
// result (app.CollectPage, #237): for each page size the walk serves every expected row once and in order, a page that
// gives a continuation is full and is followed by at least one more served row, an empty page gives none, and the walk
// ends without one, so a tail of rows the caller cannot read never makes a phantom next page. A token cannot be compared
// with a row, so at every continuation promote moves the last expected row to just after the page's last row, before the
// hidden row that follows it, and the continuation must serve it first: a token on a hidden or unserved row skips it.
func assertMCPServedCursors(t *testing.T, expected []uuid.UUID, sizes []int, ask func(size int, cursor string) ([]uuid.UUID, string),
	promote func(after, row uuid.UUID) (undo func())) {
	t.Helper()
	require.NotEmpty(t, expected)
	for _, size := range sizes {
		var walked []uuid.UUID
		for cursor, pages := "", 0; ; pages++ {
			require.LessOrEqual(t, pages, len(expected)+1, "paging by %d ends", size)
			ids, next := ask(size, cursor)
			require.LessOrEqual(t, len(ids), size)
			if len(ids) == 0 {
				require.Empty(t, next, "an empty page has no continuation (size %d)", size)
				break
			}
			walked = append(walked, ids...)
			if next == "" {
				break
			}
			require.Len(t, ids, size, "a page that gives a continuation is full (size %d)", size)
			require.Less(t, len(walked), len(expected), "a continuation after the last visible row is a phantom next page (size %d)", size)
			undo := promote(ids[len(ids)-1], expected[len(expected)-1])
			shown, _ := ask(size, next)
			undo()
			require.NotEmpty(t, shown, "size %d", size)
			require.Equal(t, expected[len(expected)-1], shown[0], "the continuation resumes right after the last row served (size %d)", size)
			cursor = next
		}
		require.Equal(t, expected, walked, "paging by %d serves every visible row once, in order", size)
	}
}

// promoteMCPEntity moves an entity's updated_at to just after another's, for assertMCPServedCursors.
func promoteMCPEntity(t *testing.T, f *documentFixture) func(after, row uuid.UUID) func() {
	return func(after, row uuid.UUID) func() {
		t.Helper()
		var was time.Time
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH was AS (SELECT updated_at FROM entity WHERE id=$2)
 UPDATE entity SET updated_at=(SELECT updated_at FROM entity WHERE id=$1)-interval '1 microsecond' WHERE id=$2
 RETURNING (SELECT updated_at FROM was)`, after, row).Scan(&was))
		return func() {
			_, err := f.pool.Exec(t.Context(), `UPDATE entity SET updated_at=$2 WHERE id=$1`, row, was)
			require.NoError(t, err)
		}
	}
}

func TestMCPAnalyzeContributionsOverHTTP(t *testing.T) {
	t.Parallel()
	trace := &mcpChoiceTrace{}
	f := newDocumentFixture(t, trace)
	ctx := t.Context()
	insertPost := func(parent, creator uuid.UUID, kind, title, description string, responses ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		var responseKind *string
		if len(responses) != 0 {
			responseKind = &responses[0]
		}
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,$3,NULL,$4,$2),$5::authz_entity_kind,$6::authz_entity_kind,
 CASE WHEN $6='document' THEN '{"allowed_document_types":["excalidraw","richtext"]}'::jsonb ELSE '{}'::jsonb END
 RETURNING id`, parent, creator, title, description, kind, responseKind).Scan(&id))
		return id
	}
	callout := insertPost(f.space, f.admin, "text", "Shared callout", "", "text")
	linkCallout := insertPost(f.space, f.admin, "text", "Shared callout", "", "link")
	documentCallout := insertPost(f.space, f.admin, "text", "Shared callout", "", "document")
	textPost := insertPost(callout, f.member, "text", "Text response", "Response body")
	linkPost := insertPost(linkCallout, f.member, "link", "Link response", "Reference")
	boardPost := insertPost(documentCallout, f.admin, "document", "Live board", "Board details")
	memoPost := insertPost(documentCallout, f.admin, "document", "Memo", "Memo details")
	_, err := f.pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri)
 SELECT $1,id,'https://example.test/contribution' FROM attribute_type WHERE namespace='core.link_role' AND name='item'`, linkPost)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO room(id,kind)
 SELECT create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments'`, textPost, f.member)
	require.NoError(t, err)
	for _, doc := range []struct {
		parent uuid.UUID
		kind   string
	}{{boardPost, "excalidraw"}, {memoPost, "richtext"}} {
		_, err := f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Nested document',NULL,NULL,$2,$3),$3,'content'`,
			doc.parent, f.admin, doc.kind)
		require.NoError(t, err)
	}

	hidden := insertPost(f.space, f.admin, "text", "Withheld callout", "", "text")
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, hidden)
	require.NoError(t, err)
	outsiderPost := insertPost(hidden, f.outsider, "text", "Own private response", "")
	newest := make([]uuid.UUID, 1, 3)
	newest[0] = outsiderPost
	for range 2 {
		newest = append(newest, insertPost(hidden, f.admin, "text", "Withheld response", ""))
	}
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at=now()+interval '1 day' WHERE id=ANY($1::uuid[])`, newest)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at=now()-interval '1 day' WHERE id=ANY($1::uuid[])`, []uuid.UUID{textPost, linkPost, boardPost, memoPost})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at=now()-interval '2 days' WHERE id=$1`, insertPost(hidden, f.admin, "text", "Withheld response", ""))
	require.NoError(t, err)

	assistant := createMCPAssistant(t, f)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='analyze_contributions'`, f.member)
	require.NoError(t, err)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"contrib-member": f.member, "contrib-outsider": f.outsider, "contrib-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	published := discoverMCPTools(t, router, "contrib-member", "")
	schema := mountedMCPOutput(t, published, "analyze_contributions")
	invoke := func(token, subject string, args map[string]any) (string, bool) {
		t.Helper()
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "analyze_contributions", "arguments": args}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(request))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if subject != "" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var wire struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Content, 1, res.Body.String())
		if !wire.Result.IsError {
			assertMCPStructuredResult(t, schema, wire.Result.Content[0].Text, wire.Result.StructuredContent)
		}
		return wire.Result.Content[0].Text, wire.Result.IsError
	}
	decode := func(token, subject string, args map[string]any) map[string]any {
		t.Helper()
		text, failed := invoke(token, subject, args)
		require.False(t, failed, text)
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &data))
		return data
	}
	spaceScope := "space:" + f.space.String()
	calloutScope := "callout:" + callout.String()
	// limit 1, three responses the member cannot read, then readable ones: the read goes on past the withheld three
	// (rounds deciding 2, then 4 rows) and serves the first readable response (#237)
	before := trace.contributions.Load()
	result := decode("contrib-member", "", map[string]any{"scope": spaceScope, "limit": 1})
	require.Equal(t, before+2, trace.contributions.Load())
	require.NotContains(t, fmt.Sprint(result), "Withheld")
	require.Equal(t, spaceScope, result["scope"])
	require.Len(t, result["recentActivity"], 1)
	require.Equal(t, true, result["hasMore"])
	cursor := result["nextCursor"]
	require.NotEmpty(t, cursor)
	var handle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.space).Scan(&handle))
	byHandle := decode("contrib-member", "", map[string]any{"scope": "space:" + handle, "limit": 1})
	handleCursor := byHandle["nextCursor"]
	require.NotEmpty(t, handleCursor)
	require.NotEqual(t, cursor, handleCursor, "each token uses its own nonce")
	delete(result, "nextCursor")
	delete(byHandle, "nextCursor")
	require.Equal(t, result, byHandle)
	before = trace.contributions.Load()
	tail := decode("contrib-member", "", map[string]any{"scope": "space:" + handle, "cursor": cursor})
	require.Equal(t, before+1, trace.contributions.Load())
	require.Len(t, tail["recentActivity"], 3)
	require.NotContains(t, fmt.Sprint(tail), result["recentActivity"].([]any)[0].(map[string]any)["id"], "each response is served once")
	require.Equal(t, false, tail["hasMore"])
	require.NotContains(t, tail, "nextCursor")
	require.Equal(t, tail, decode("contrib-member", "", map[string]any{"scope": spaceScope, "cursor": handleCursor}))
	message, denied := invoke("contrib-outsider", "", map[string]any{"scope": spaceScope, "cursor": cursor})
	require.True(t, denied)
	require.Contains(t, message, "[VALIDATION]")

	content := decode("contrib-member", "", map[string]any{"scope": spaceScope, "analysisType": "content"})
	require.Equal(t, float64(4), content["totalAnalyzed"])
	entries := content["contributions"].([]any)
	for i, entry := range entries {
		item := entry.(map[string]any)
		parents := map[string]uuid.UUID{"post": callout, "link": linkCallout, "whiteboard": documentCallout, "memo": documentCallout}
		require.Equal(t, map[string]any{"calloutId": parents[item["type"].(string)].String(), "calloutName": "Shared callout"}, item["context"])
		if i > 0 {
			require.Greater(t, entries[i-1].(map[string]any)["id"].(string), item["id"].(string), "equal dates use descending IDs")
		}
		switch item["type"] {
		case "post":
			require.Equal(t, map[string]any{"postContent": "Response body", "commentCount": float64(1)}, item["content"])
		case "link":
			require.Equal(t, map[string]any{"uri": "https://example.test/contribution"}, item["content"])
		case "whiteboard":
			require.Equal(t, "Live board", item["title"])
			require.NotContains(t, item, "content")
		case "memo":
			require.Equal(t, "Memo", item["title"])
			require.NotContains(t, item, "content")
		default:
			t.Fatalf("unexpected contribution type: %v", item["type"])
		}
	}
	semantic := decode("contrib-member", "", map[string]any{"scope": calloutScope, "analysisType": "semantic", "contributionTypes": []string{"post"}})
	require.Equal(t, "1 posts, 1 by you", semantic["hint"])
	require.Equal(t, []any{"Text response", "Response body", "Response body"}, semantic["allTexts"])
	require.Len(t, semantic["contributions"], 1)
	ownArgs := map[string]any{"scope": "my_contributions", "analysisType": "content"}
	own := decode("contrib-member", "", ownArgs)
	require.Equal(t, float64(2), own["totalAnalyzed"])
	require.Equal(t, own, decode("contrib-assistant", f.member.String(), ownArgs))
	outside := decode("contrib-outsider", "", ownArgs)
	require.Equal(t, float64(1), outside["totalAnalyzed"])
	require.NotContains(t, outside["contributions"].([]any)[0], "context")
	outsideSummary := decode("contrib-outsider", "", map[string]any{"scope": "my_contributions"})
	require.Equal(t, float64(1), outsideSummary["summary"].(map[string]any)["uniqueCallouts"])
	require.Equal(t, outside, decode("contrib-outsider", "", map[string]any{"scope": spaceScope, "analysisType": "content"}),
		"the readable space face does not grant READ of other actors' responses")

	for _, scope := range []string{"callout:" + hidden.String(), "callout:" + uuid.NewString(), "space:" + uuid.NewString()} {
		text, failed := invoke("contrib-outsider", "", map[string]any{"scope": scope})
		require.True(t, failed, "%s returned %s", scope, text)
		require.Contains(t, text, "[FORBIDDEN] Use an address or ID your current account can read. errorId=")
	}
	for _, args := range []map[string]any{{"scope": "unknown"}, {"scope": "my_contributions", "contributionTypes": []string{"bad"}}, {"scope": "my_contributions", "analysisType": "bad"}} {
		text, failed := invoke("contrib-member", "", args)
		require.True(t, failed)
		require.Contains(t, text, "[VALIDATION]")
	}
	empty := decode("contrib-outsider", "", map[string]any{"scope": "my_contributions", "analysisType": "semantic", "contributionTypes": []string{"memo"}})
	require.Equal(t, "no contributions found", empty["hint"])
	require.Empty(t, empty["contributions"])
	require.Empty(t, empty["allTexts"])
	for _, query := range []string{"ListMCPContributionCandidates", "ReadSubtreePage"} {
		trace.fail.Store(&query)
		text, failed := invoke("contrib-member", "", ownArgs)
		trace.fail.Store(nil)
		require.True(t, failed)
		require.Contains(t, text, "[UNAVAILABLE]")
	}
	assertMCPContributionRounds(t, f, trace, invoke, decode, insertPost(f.space, f.admin, "text", "Interleaved callout", "", "text"), hidden)
}

// The space holds four readable responses and four withheld ones, the oldest withheld: a full page followed only by it
// gives no continuation, and a size below one is invalid. Then over 600 responses that alternate between a readable callout
// and a withheld one, a page of 50 decides 51 rows, then 102, and stops when it has the page and the readable row after it;
// a late page costs the same rounds (#237).
func assertMCPContributionRounds(t *testing.T, f *documentFixture, trace *mcpChoiceTrace, invoke func(token, subject string, args map[string]any) (string, bool),
	decode func(token, subject string, args map[string]any) map[string]any, readable, withheld uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	spaceScope := "space:" + f.space.String()
	full := decode("contrib-member", "", map[string]any{"scope": spaceScope, "limit": 4, "analysisType": "content"})
	require.Equal(t, float64(4), full["totalAnalyzed"])
	require.Equal(t, false, full["hasMore"], "a full page followed only by a withheld response gives no continuation")
	for _, limit := range []any{0, -1} {
		message, denied := invoke("contrib-member", "", map[string]any{"scope": spaceScope, "limit": limit})
		require.True(t, denied)
		require.Contains(t, message, "[VALIDATION]", "a size below one is invalid")
	}
	wide := decode("contrib-member", "", map[string]any{"scope": spaceScope, "limit": int64(math.MaxInt32) + 1, "analysisType": "content"})
	require.Equal(t, float64(4), wide["totalAnalyzed"], "a limit beyond int32 is served as the page maximum")
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',CASE WHEN n%2=1 THEN $1::uuid ELSE $2::uuid END,'interleaved-'||n,'Interleaved',NULL,NULL,$3),'text'
 FROM generate_series(1,600) n`, readable, withheld, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity SET updated_at=now()-interval '3 days'-substr(handle,13)::int*interval '1 second'
 WHERE handle LIKE 'interleaved-%' AND parent_id IN ($1,$2)`, readable, withheld)
	require.NoError(t, err)
	var cursor any
	seen := map[string]bool{}
	for page := range 3 {
		args := map[string]any{"scope": spaceScope, "limit": 50, "analysisType": "content"}
		if cursor != nil {
			args["cursor"] = cursor
		}
		statements, rows := trace.contributions.Load(), trace.sourceRows.Load()
		data := decode("contrib-member", "", args)
		require.Equal(t, float64(50), data["totalAnalyzed"], "page %d is full", page)
		for _, item := range data["contributions"].([]any) {
			id := item.(map[string]any)["id"].(string)
			require.False(t, seen[id], "a response is served once")
			seen[id] = true
		}
		require.EqualValues(t, 2, trace.contributions.Load()-statements, "page %d: two rounds", page)
		read := trace.sourceRows.Load() - rows
		require.LessOrEqual(t, read, int64(52+103), "page %d: each round returns its span after the last row decided", page)
		t.Logf("analyze_contributions page %d of 50 over 600 interleaved responses: 2 rounds, %d candidate rows returned", page, read)
		require.Equal(t, true, data["hasMore"])
		cursor = data["nextCursor"]
	}
	// hidden rows at the head, in every gap and at the tail (the oldest response is withheld)
	rows, err := f.pool.Query(ctx, `SELECT e.id FROM entity e JOIN entity c ON c.id=e.parent_id AND c.entity_type='post'
 WHERE e.entity_type='post' AND c.parent_id=$1 AND c.id<>$2 ORDER BY e.updated_at DESC,e.id DESC`, f.space, withheld)
	require.NoError(t, err)
	expected, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	assertMCPServedCursors(t, expected, []int{50, 500}, func(size int, cursor string) ([]uuid.UUID, string) {
		args := map[string]any{"scope": spaceScope, "limit": size, "analysisType": "content"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		data := decode("contrib-member", "", args)
		items := data["contributions"].([]any)
		ids := make([]uuid.UUID, 0, len(items))
		for _, item := range items {
			ids = append(ids, uuid.MustParse(item.(map[string]any)["id"].(string)))
		}
		next, _ := data["nextCursor"].(string)
		return ids, next
	}, promoteMCPEntity(t, f))
}

type communityActivityTrace struct {
	postPageTracer
	fail    atomic.Pointer[string]
	current atomic.Pointer[pgx.TraceQueryStartData]
}

func (t *communityActivityTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = t.postPageTracer.TraceQueryStart(ctx, conn, data)
	if strings.HasPrefix(data.SQL, "-- name: NativeCurrentMessages ") {
		t.current.Store(&data)
	}
	if name := t.fail.Load(); name != nil && strings.HasPrefix(data.SQL, "-- name: "+*name+" ") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func TestMCPCommunityActivityOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	faults := &communityActivityTrace{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	child := func(parent uuid.UUID, title string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,NULL,$2,
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',
 CASE WHEN $1=platform_id() THEN (SELECT account_id FROM space WHERE id=$3) END,$4)`, parent, title, f.space, f.admin).Scan(&id))
		return id
	}
	childSpace := child(f.space, "Joined child")
	privateSpace := child(f.space, "Withheld child")
	emptySpace := child(entity.PlatformID, "Admin community without activity")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'admin')`, f.member, childSpace, emptySpace)
	post := func(space uuid.UUID, title string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,$2,NULL,'Current description',$3),'text' RETURNING id`,
			space, title, f.admin).Scan(&id))
		return id
	}
	parentPost := post(f.space, "Parent activity")
	childPost := post(childSpace, "Child activity")
	privatePost := post(privateSpace, "Private activity")
	hiddenPost := post(f.space, "Withheld subject")
	exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, hiddenPost)
	exec(`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 VALUES('post-created',$1,$2,$3,$3,true,now()-interval '2 hours'),
 ('post-created',$4,$5,$6,$3,true,now()-interval '1 hour'),
 ('post-created',$4,$7,$8,$3,true,now()-interval '10 minutes'),
 ('post-created',$4,$9,$3,$3,true,now()-interval '30 minutes'),
 ('post-created',$4,$2,$3,$3,true,now()-interval '40 days'),
 ('whiteboard-created',$4,$2,$3,$3,false,now())`, f.member, parentPost, f.space, f.admin, childPost, childSpace, privatePost, privateSpace, hiddenPost)
	assistant := createMCPAssistant(t, f)
	exec(`INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.member)
	exec(`INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='community_activity_summary'`, f.member)
	exec(`UPDATE attribute_type SET options=jsonb_set(options,'{activity,legacy_kind}','"fixture-calendar-event"')
 WHERE kind='outbox' AND options#>>'{activity,legacy_kind}'='calendar-event-created'`)
	publicConfig, err := f.store.LoadPublicConfig(ctx)
	require.NoError(t, err)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"community-member": f.member, "community-outsider": f.outsider, "community-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	var key fixtureMCPKey
	require.Empty(t, f.call(t, f.member, mintFixtureKey, map[string]any{"input": map[string]any{
		"actor": f.member, "name": "Activity catalogue", "scopes": []string{"tools"},
	}}, &key))
	assertMCPActivityKinds(t, router, publicConfig.ActivityKinds, "community-member", key.MintAPIKey.Plaintext)
	published := discoverMCPTools(t, router, "community-member", "")
	schema := mountedMCPOutput(t, published, "community_activity_summary")
	invoke := func(token, subject string, args map[string]any) (map[string]any, string, *postPageTrace) {
		t.Helper()
		trace := &postPageTrace{statements: make(map[string]postPageStatement)}
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "community_activity_summary", "arguments": args}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(context.WithValue(ctx, postPageTraceKey{}, trace), http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(request))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if subject != "" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var wire struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Content, 1, res.Body.String())
		if !wire.Result.IsError {
			assertMCPStructuredResult(t, schema, wire.Result.Content[0].Text, wire.Result.StructuredContent)
		}
		text := wire.Result.Content[0].Text
		if wire.Result.IsError {
			return nil, text, trace
		}
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &data))
		return data, "", trace
	}
	result, failure, trace := invoke("community-member", "", map[string]any{})
	require.Empty(t, failure)
	require.Equal(t, f.member.String(), result["userId"])
	require.Equal(t, float64(3), result["totalSpaces"])
	require.Equal(t, map[string]any{"totalActivities": float64(3), "myActivities": float64(1), "byType": map[string]any{"post-created": float64(3)}}, result["summary"])
	require.Equal(t, 1, trace.statements["ListMCPCommunities"].Calls)
	require.Equal(t, 1, trace.statements["ListMCPReadableActivityScopes"].Calls)
	require.Equal(t, 1, trace.statements["ListMCPCommunityActivity"].Calls)
	require.Zero(t, trace.statements["DecideAccess"].Calls, "READ on the subjects is decided inside the event read")
	t.Logf("summary statements: %+v", trace.statements)
	spaces := result["spaces"].([]any)
	require.Equal(t, f.space.String(), spaces[0].(map[string]any)["spaceId"])
	require.Equal(t, childSpace.String(), spaces[1].(map[string]any)["spaceId"])
	require.Equal(t, emptySpace.String(), spaces[2].(map[string]any)["spaceId"])
	require.Equal(t, "admin", spaces[2].(map[string]any)["role"])
	require.NotContains(t, spaces[2].(map[string]any), "mostRecentActivity")
	delegate, failure, _ := invoke("community-assistant", f.member.String(), map[string]any{"types": []string{"post-created"}})
	require.Empty(t, failure)
	require.Equal(t, result, delegate)
	limited, failure, limitedTrace := invoke("community-member", "", map[string]any{"limit": 1, "types": []string{}})
	require.Empty(t, failure)
	require.Equal(t, float64(2), limited["summary"].(map[string]any)["totalActivities"])
	require.Equal(t, 2, limitedTrace.statements["ListMCPCommunityActivity"].Calls,
		"the withheld child uses no slot, and the withheld subject leaves the readable row after the page to a second round")
	detailed, failure, _ := invoke("community-member", "", map[string]any{"analysisType": "detailed"})
	require.Empty(t, failure)
	require.Equal(t, float64(3), detailed["totalActivities"])
	require.Len(t, detailed["activitiesBySpace"].(map[string]any), 2)
	require.NotContains(t, fmt.Sprint(detailed), hiddenPost.String())
	require.NotContains(t, fmt.Sprint(detailed), privatePost.String())
	require.Contains(t, fmt.Sprint(detailed), "Parent activity - Current description")
	semantic, failure, _ := invoke("community-member", "", map[string]any{"analysisType": "semantic", "daysBack": 365})
	require.Empty(t, failure)
	require.Equal(t, float64(4), semantic["stats"].(map[string]any)["totalActivities"])
	require.Contains(t, semantic["interpretation"], "Your participation rate: 25%")
	// no 365-day ceiling (#237): the widest window the argument takes reads all there is
	widest, failure, _ := invoke("community-member", "", map[string]any{"analysisType": "semantic", "daysBack": math.MaxInt32})
	require.Empty(t, failure)
	require.Equal(t, semantic["stats"], widest["stats"])
	widest, failure, _ = invoke("community-member", "", map[string]any{"analysisType": "semantic",
		"daysBack": int64(math.MaxInt32) + 1, "limit": int64(math.MaxInt32) + 1})
	require.Empty(t, failure, "values beyond int32 are held, not refused")
	require.Equal(t, semantic["stats"], widest["stats"])
	quiet := child(entity.PlatformID, "Earlier community")
	busy := child(entity.PlatformID, "Busier community")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member')`, f.member, quiet, busy)
	for _, activity := range []struct {
		root uuid.UUID
		n    int
		name string
	}{{quiet, 1, "First highlight"}, {busy, 20, "Busier highlight"}} {
		for i := range activity.n {
			id := post(activity.root, fmt.Sprintf("%s %d", activity.name, i+1))
			exec(`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES('callout-published',$1,$2,$3,$3)`, f.member, id, activity.root)
		}
	}
	highlights, failure, _ := invoke("community-member", "", map[string]any{"analysisType": "semantic", "types": []string{"callout-published"}})
	require.Empty(t, failure)
	require.Len(t, highlights["recentHighlights"], 20)
	require.Contains(t, highlights["recentHighlights"].([]any)[0], "First highlight 1")
	require.Equal(t, "Busier community", highlights["spaces"].([]any)[0].(map[string]any)["name"])
	outside, failure, _ := invoke("community-outsider", "", map[string]any{})
	require.Empty(t, failure)
	require.Equal(t, "You are not a member of any communities yet.", outside["message"])
	_, failure, trace = invoke("community-member", "", map[string]any{"types": []string{"calendar-event-created"}})
	require.Contains(t, failure, "[VALIDATION]")
	require.Zero(t, trace.statements["ListMCPCommunityActivity"].Calls)
	_, failure, trace = invoke("community-member", "", map[string]any{"types": []string{"fixture-calendar-event"}})
	require.Empty(t, failure)
	require.Equal(t, 1, trace.statements["ListMCPCommunityActivity"].Calls)
	_, failure, _ = invoke("community-member", "", map[string]any{"analysisType": "unsupported"})
	require.Contains(t, failure, "[VALIDATION]")
	empty, failure, _ := invoke("community-member", "", map[string]any{"analysisType": "detailed", "types": []string{"memo-created"}})
	require.Empty(t, failure)
	require.Equal(t, float64(0), empty["totalActivities"])
	moderate, failure, _ := invoke("community-member", "", map[string]any{"daysBack": 365, "types": []string{"post-created"}})
	require.Empty(t, failure)
	require.Contains(t, moderate["hint"], "moderate engagement")
	for _, statement := range []string{"ListMCPCommunities", "ReadSubtreePage", "ListMCPReadableActivityScopes", "ListMCPCommunityActivity"} {
		faults.fail.Store(&statement)
		_, failure, _ = invoke("community-member", "", map[string]any{"analysisType": "detailed"})
		require.Contains(t, failure, "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.", statement)
		faults.fail.Store(nil)
	}

	commentsRoom := func(parent uuid.UUID) uuid.UUID {
		t.Helper()
		var room uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 SELECT create_entity_with_profile('room',$1,NULL,'Activity comments',p_created_by=>$2),'comments' RETURNING id`, parent, f.admin).Scan(&room))
		return room
	}
	writeMessage := func(room uuid.UUID, timestamp int64, kind, payload string, target *uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,relation_id,relation_kind)
 SELECT $1,$2,id,$3,$4::jsonb,$5::uuid,CASE WHEN $5::uuid IS NOT NULL THEN name END FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name=$6 RETURNING id`, room, timestamp, f.member, payload, target, kind).Scan(&id))
		return id
	}
	body := func(text string) string { return fmt.Sprintf(`{"body":%q,"refs":{"actors":[],"subjects":[]}}`, text) }
	card := func(kind string, post, scope, message uuid.UUID) {
		t.Helper()
		exec(`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload,visibility)
 VALUES($1,$2,$3,$4,$5,jsonb_build_object('message_id',$6::uuid),true)`, kind, f.member, post, scope, f.space, message)
	}
	room := commentsRoom(parentPost)
	message := writeMessage(room, 1, "text", body("Original activity comment"), nil)
	card("post-comment", parentPost, f.space, message)
	comments, failure, commentTrace := invoke("community-member", "", map[string]any{"types": []string{"post-comment"}})
	require.Empty(t, failure)
	require.Equal(t, float64(1), comments["summary"].(map[string]any)["totalActivities"])
	require.Equal(t, 1, commentTrace.statements["ListMCPCommunityActivity"].Calls)
	require.Zero(t, commentTrace.statements["NativeCurrentMessages"].Calls)
	require.NotContains(t, fmt.Sprint(comments), "Original activity comment")
	assertExcerpt := func(want string, absent ...string) {
		t.Helper()
		for _, mode := range []string{"detailed", "semantic"} {
			data, failure, trace := invoke("community-member", "", map[string]any{"analysisType": mode, "types": []string{"post-comment"}})
			require.Empty(t, failure)
			require.Equal(t, 1, trace.statements["NativeCurrentMessages"].Calls)
			if want != "" {
				require.Contains(t, fmt.Sprint(data), want)
			}
			for _, text := range absent {
				require.NotContains(t, fmt.Sprint(data), text)
			}
		}
	}
	assertExcerpt("Original activity comment")
	writeMessage(room, 2, "replace", body("Edited activity comment"), &message)
	assertExcerpt("Edited activity comment", "Original activity comment")
	writeMessage(room, 3, "redaction", `{"refs":{"actors":[],"subjects":[]}}`, &message)
	assertExcerpt("", "Original activity comment", "Edited activity comment", "description:")

	for i, payload := range []string{
		`{"body":42,"refs":{"actors":[],"subjects":[]}}`,
		`{"body":null,"refs":{"actors":[],"subjects":[]}}`,
	} {
		broken := writeMessage(room, int64(4+i), "text", payload, nil)
		card("update-sent", parentPost, f.space, broken)
		_, failure, _ = invoke("community-member", "", map[string]any{"analysisType": "detailed", "types": []string{"update-sent"}, "limit": 1})
		require.Contains(t, failure, "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.")
	}
	statement := "NativeCurrentMessages"
	faults.fail.Store(&statement)
	_, failure, _ = invoke("community-member", "", map[string]any{"analysisType": "semantic", "types": []string{"post-comment"}})
	require.Contains(t, failure, "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.")
	faults.fail.Store(nil)

	second := writeMessage(room, 6, "text", body("Second activity comment"), nil)
	card("post-comment", parentPost, f.space, second)
	otherRoom := commentsRoom(childPost)
	third := writeMessage(otherRoom, 1, "text", body("Child activity comment"), nil)
	card("discussion-comment", parentPost, f.space, second)
	card("discussion-comment", childPost, childSpace, third)
	for _, cell := range []struct {
		kind            string
		rooms, messages []uuid.UUID
		cards, verdicts int
	}{
		{"post-comment", []uuid.UUID{room, room}, []uuid.UUID{message, second}, 2, 1},
		{"discussion-comment", []uuid.UUID{room, otherRoom}, []uuid.UUID{second, third}, 3, 2},
	} {
		data, failure, trace := invoke("community-member", "", map[string]any{"analysisType": "detailed", "types": []string{cell.kind}})
		require.Empty(t, failure)
		require.Equal(t, float64(cell.cards), data["totalActivities"])
		require.Equal(t, 1, trace.statements["NativeCurrentMessages"].Calls)
		query := faults.current.Load()
		gotRooms, gotMessages := query.Args[0].([]uuid.UUID), query.Args[1].([]uuid.UUID)
		pairs := make(map[uuid.UUID]uuid.UUID)
		for i, id := range gotMessages {
			require.NotContains(t, pairs, id, "overlapping roots must share the same message read")
			pairs[id] = gotRooms[i]
		}
		require.Len(t, pairs, len(cell.messages))
		for i, id := range cell.messages {
			require.Equal(t, cell.rooms[i], pairs[id])
		}
		assertMCPCurrentMessageRoomCount(t, f, query, cell.verdicts)
	}

	hiddenRoom := commentsRoom(privatePost)
	hiddenMessage := writeMessage(hiddenRoom, 1, "text", body("Withheld activity comment"), nil)
	card("discussion-comment", parentPost, f.space, hiddenMessage)
	card("discussion-comment", parentPost, f.space, uuid.New())
	for _, mode := range []string{"detailed", "semantic"} {
		data, failure, trace := invoke("community-member", "", map[string]any{"analysisType": mode, "types": []string{"discussion-comment"}})
		require.Empty(t, failure)
		require.Equal(t, 1, trace.statements["NativeCurrentMessages"].Calls)
		require.Contains(t, fmt.Sprint(data), "Child activity comment")
		require.NotContains(t, fmt.Sprint(data), "Withheld activity comment")
	}

	assertMCPSparseCommunities(t, f, invoke, child, post, quiet)
	assertMCPActivityRounds(t, f, invoke, busy)
}

// assertMCPSparseCommunities gives the quiet community and four new ones three withheld memo events each above two
// readable ones and a withheld tail, and reads them by pages of 1 with two of them joined, then all five.
func assertMCPSparseCommunities(t *testing.T, f *documentFixture, invoke func(token, subject string, args map[string]any) (map[string]any, string, *postPageTrace),
	child, post func(uuid.UUID, string) uuid.UUID, quiet uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	sparse := append(make([]uuid.UUID, 0, 5), quiet)
	for i := range 4 {
		sparse = append(sparse, child(entity.PlatformID, fmt.Sprintf("Sparse community %d", i+1)))
	}
	events := make([][2]uuid.UUID, 0, len(sparse)) // each community's readable event and the older readable one
	for _, root := range sparse {
		visibleMemo, olderMemo, hiddenMemo := post(root, "Readable memo event"), post(root, "Older readable memo event"), post(root, "Withheld memo event")
		exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, hiddenMemo)
		var readable [2]uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `WITH added AS (INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
 VALUES('memo-created',$1,$2,$3,$3,now()-interval '2 hours'),
 ('memo-created',$1,$4,$3,$3,now()-interval '1 hour'),
 ('memo-created',$1,$4,$3,$3,now()-interval '30 minutes'),
 ('memo-created',$1,$4,$3,$3,now()),
 ('memo-created',$1,$5,$3,$3,now()-interval '3 hours'),
 ('memo-created',$1,$4,$3,$3,now()-interval '4 hours') RETURNING id,subject_id)
 SELECT (SELECT id FROM added WHERE subject_id=$2),(SELECT id FROM added WHERE subject_id=$5)`,
			f.admin, visibleMemo, root, hiddenMemo, olderMemo).Scan(&readable[0], &readable[1]))
		events = append(events, readable)
	}
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, sparse[1])
	statements, _ := assertMCPSparseActivity(t, invoke, events[:2])
	exec(`INSERT INTO credential(actor_id,resource_id,role) SELECT $1,unnest($2::uuid[]),'member'`, f.member, sparse[2:])
	wider, cursor := assertMCPSparseActivity(t, invoke, events)
	require.Equal(t, statements, wider, "five sparse communities cost the statements of two")
	exec(`DELETE FROM credential WHERE actor_id=$1 AND resource_id=ANY($2)`, f.member, sparse)
	args := map[string]any{"analysisType": "detailed", "types": []string{"memo-created"}, "limit": 1, "cursor": cursor}
	last, failure, _ := invoke("community-member", "", args)
	require.Empty(t, failure)
	require.Equal(t, false, last["hasMore"])
	require.Zero(t, last["totalActivities"])
	require.NotContains(t, fmt.Sprint(last), "Readable memo event")
}

// assertMCPSparseActivity reads pages of 1 from the communities of events, each holding three withheld events above its
// two readable ones and a withheld tail. Each community decides 2 events, then 4, and the communities share both rounds,
// so the request costs the same statements however many communities there are (#237); the budget pins that count. It
// returns the first page's statement count and continuation.
func assertMCPSparseActivity(t *testing.T, invoke func(token, subject string, args map[string]any) (map[string]any, string, *postPageTrace),
	events [][2]uuid.UUID) (int, string) {
	t.Helper()
	page := func(cursor any, want int) (map[string]any, *postPageTrace) {
		t.Helper()
		args := map[string]any{"analysisType": "detailed", "types": []string{"memo-created"}, "limit": 1}
		if cursor != nil {
			args["cursor"] = cursor
		}
		data, failure, trace := invoke("community-member", "", args)
		require.Empty(t, failure)
		served := make([]uuid.UUID, 0, len(events))
		for _, card := range data["recentActivities"].([]any) {
			served = append(served, uuid.MustParse(card.(map[string]any)["id"].(string)))
		}
		expected := make([]uuid.UUID, 0, len(events))
		for _, readable := range events {
			expected = append(expected, readable[want])
		}
		require.ElementsMatch(t, expected, served)
		return data, trace
	}
	first, trace := page(nil, 0)
	require.Equal(t, true, first["hasMore"])
	require.NotEmpty(t, first["nextCursor"])
	require.Equal(t, 2, trace.statements["ListMCPCommunityActivity"].Calls, "%d communities share each round", len(events))
	require.Equal(t, 1, trace.statements["ListMCPReadableActivityScopes"].Calls)
	require.Zero(t, trace.statements["DecideAccess"].Calls, "withheld events never leave the event read")
	require.Zero(t, trace.statements["NativeCurrentMessages"].Calls)
	last, _ := page(first["nextCursor"], 1)
	require.Equal(t, false, last["hasMore"], "a full page followed only by a withheld event gives no continuation")
	require.NotContains(t, last, "nextCursor")
	count := func(trace *postPageTrace) (sample testkit.BudgetSample) {
		for name, statement := range trace.statements {
			if name == "begin" || name == "commit" || name == "rollback" {
				sample.SQLControls += statement.Calls
			} else {
				sample.SQLQueries += statement.Calls
			}
		}
		return sample
	}
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		_, trace := page(nil, 0)
		sample := count(trace)
		sample.Elapsed = time.Since(start)
		samples = append(samples, sample)
	}
	testkit.AssertNamedBudget(t, "MCP community_activity_summary", fmt.Sprintf("page of 1 in %d sparse communities", len(events)), samples)
	t.Logf("community_activity_summary page of 1 in %d sparse communities: %+v", len(events), trace.statements)
	return count(trace).SQLQueries, first["nextCursor"].(string)
}

// A size below one is invalid. Over 600 events in one community whose subjects alternate between readable and withheld, a
// page of 50 decides 51 events, then 102, and a late page costs the same rounds (#237).
func assertMCPActivityRounds(t *testing.T, f *documentFixture, invoke func(token, subject string, args map[string]any) (map[string]any, string, *postPageTrace), busy uuid.UUID) {
	t.Helper()
	for _, limit := range []any{0, -1} {
		_, failure, _ := invoke("community-member", "", map[string]any{"limit": limit})
		require.Contains(t, failure, "[VALIDATION]", "a size below one is invalid")
	}
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,'activity-subject-'||n,'Activity subject',NULL,'Current description',$2),'text'
 FROM generate_series(1,600) n`, busy, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar FROM entity
 WHERE parent_id=$1 AND handle LIKE 'activity-subject-%' AND substr(handle,18)::int%2=0
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, busy)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
 SELECT 'memo-created',$2,id,$1,$1,now()-interval '5 days'-substr(handle,18)::int*interval '1 second' FROM entity
 WHERE parent_id=$1 AND handle LIKE 'activity-subject-%'`, busy, f.admin)
	require.NoError(t, err)
	args := map[string]any{"analysisType": "detailed", "types": []string{"memo-created"}, "limit": 50}
	seen := map[string]bool{}
	for page := range 3 {
		data, failure, trace := invoke("community-member", "", args)
		require.Empty(t, failure)
		require.Equal(t, float64(50), data["totalActivities"], "page %d is full", page)
		for _, card := range data["recentActivities"].([]any) {
			id := card.(map[string]any)["id"].(string)
			require.False(t, seen[id], "an event is served once")
			seen[id] = true
		}
		read := trace.statements["ListMCPCommunityActivity"]
		require.Equal(t, 2, read.Calls, "page %d: two rounds", page)
		require.LessOrEqual(t, read.Rows, int64(52+103), "page %d: each round returns its span after the last event decided", page)
		t.Logf("community_activity_summary page %d of 50 over 600 interleaved events: %d rounds, %d event rows read", page, read.Calls, read.Rows)
		require.Equal(t, true, data["hasMore"])
		args["cursor"] = data["nextCursor"]
	}
	// withheld events at every gap and at the tail (the oldest subject is withheld)
	rows, err := f.pool.Query(ctx, `SELECT a.id FROM activity a JOIN entity e ON e.id=a.subject_id
 WHERE a.root_id=$1 AND a.type='memo-created' AND e.handle LIKE 'activity-subject-%' AND substr(e.handle,18)::int%2=1
 ORDER BY a.created_at DESC,a.row_id DESC`, busy)
	require.NoError(t, err)
	expected, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	assertMCPServedCursors(t, expected, []int{50, 120}, func(size int, cursor string) ([]uuid.UUID, string) {
		args := map[string]any{"analysisType": "detailed", "types": []string{"memo-created"}, "limit": size}
		if cursor != "" {
			args["cursor"] = cursor
		}
		data, failure, _ := invoke("community-member", "", args)
		require.Empty(t, failure)
		cards := data["activitiesBySpace"].(map[string]any)["Busier community"].([]any)
		ids := make([]uuid.UUID, 0, len(cards))
		for _, card := range cards {
			ids = append(ids, uuid.MustParse(card.(map[string]any)["id"].(string)))
		}
		next, _ := data["nextCursor"].(string)
		return ids, next
	}, func(after, row uuid.UUID) func() {
		var was time.Time
		require.NoError(t, f.pool.QueryRow(ctx, `WITH was AS (SELECT created_at FROM activity WHERE id=$2)
 UPDATE activity SET created_at=(SELECT created_at FROM activity WHERE id=$1)-interval '1 microsecond' WHERE id=$2
 RETURNING (SELECT created_at FROM was)`, after, row).Scan(&was))
		return func() {
			_, err := f.pool.Exec(ctx, `UPDATE activity SET created_at=$2 WHERE id=$1`, row, was)
			require.NoError(t, err)
		}
	})
}

func assertMCPActivityKinds(t *testing.T, router http.Handler, kinds []app.ConfigActivityKind, tokens ...string) {
	t.Helper()
	expected := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		expected = append(expected, kind.Type)
	}
	require.IsIncreasing(t, expected)
	require.Contains(t, expected, "fixture-calendar-event")
	for _, token := range tokens {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.MCPRoute,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var wire struct {
			Result struct {
				Tools []struct {
					Name        string
					InputSchema struct {
						Properties map[string]struct {
							Items struct{ Enum []string }
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wire))
		var published []string
		for _, tool := range wire.Result.Tools {
			if tool.Name == "community_activity_summary" {
				published = tool.InputSchema.Properties["types"].Items.Enum
			}
		}
		require.Equal(t, expected, published)
	}
}

func assertMCPCurrentMessageRoomCount(t *testing.T, f *documentFixture, query *pgx.TraceQueryStartData, rooms int) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(ctx)) }()
	require.NoError(t, pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: f.member, Effective: f.member}))
	var explain []struct {
		Plan struct {
			Plans []struct {
				Name  string  `json:"Subplan Name"`
				Rows  float64 `json:"Actual Rows"`
				Loops int     `json:"Actual Loops"`
			}
		}
	}
	require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query.SQL, query.Args...).Scan(&explain))
	counts := make(map[string]int)
	for _, node := range explain[0].Plan.Plans {
		counts[node.Name] = int(node.Rows * float64(node.Loops))
	}
	require.Equal(t, rooms, counts["CTE rooms"], "distinct rooms reach the evaluator")
	require.Equal(t, rooms, counts["CTE readable"], "the shared evaluator returns one admitted verdict per room")
	t.Logf("current message statement: %d pairs, %d distinct admitted room verdicts", len(query.Args[0].([]uuid.UUID)), rooms)
}

type templateNavigationTrace struct {
	postPageTracer
	fail       atomic.Pointer[string]
	candidates atomic.Pointer[pgx.TraceQueryStartData]
}

func (t *templateNavigationTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = t.postPageTracer.TraceQueryStart(ctx, conn, data)
	if strings.HasPrefix(data.SQL, "-- name: ListMCPTemplateCandidates ") {
		t.candidates.Store(&data)
	}
	if name := t.fail.Load(); name != nil && strings.HasPrefix(data.SQL, "-- name: "+*name+" ") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func TestMCPNavigateTemplatesOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	t.Setenv("ELASTICSEARCH_URL", "") // This fixture covers list/details and the unavailable-search response.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	faults := &templateNavigationTrace{}
	f := newDocumentFixture(t, faults)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	pack := func(owner uuid.UUID, name, scope string, listed bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_pack(id,listed,discovery_scope)
 SELECT create_entity_with_profile('innovation_pack',a.id,NULL,$2,NULL,'Pack description',$1),$3,$4::discovery_scope
 FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account' RETURNING id`, owner, name, listed, scope).Scan(&id))
		return id
	}
	publicPack := pack(f.member, "Public tools", "public", true)
	directPack := pack(f.member, "Direct tools", "direct_link", true)
	unlisted := pack(f.member, "Unlisted tools", "public", false)
	private := pack(f.outsider, "Withheld tools", "own_organization", true)
	exec(`UPDATE entity SET created_at=now()-interval '2 days' WHERE id=ANY($1::uuid[])`, []uuid.UUID{publicPack, private})
	createTemplate := func(parent, owner uuid.UUID, name, kind, description string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,NULL,$3,NULL,$5,$2,
 p_detail=>jsonb_build_object('kind',$4::text,'captured_at',now()))`, parent, owner, name, kind, description).Scan(&id))
		return id
	}
	createTemplate(publicPack, f.member, "Road Map", "classification", "Exact title")
	longDescription := strings.Repeat("a", 198) + "🚀" + "cut here"
	board := createTemplate(directPack, f.member, "Road Map Extended", "document", longDescription)
	callout := createTemplate(directPack, f.member, "Conversation starter", "post", "Callout description")
	space := createTemplate(directPack, f.member, "Space starter", "space", "Space description")
	post := createTemplate(directPack, f.member, "Response starter", "response_default", "Description with mapping phrase")
	guide := createTemplate(directPack, f.member, "Shared commitments", "guidelines", "Guideline description")
	createTemplate(directPack, f.member, "Sector catalogue", "classification", "")
	unlistedTemplate := createTemplate(unlisted, f.member, "Unlisted Road Map", "classification", "Unlisted content")
	withheld := createTemplate(private, f.outsider, "Restricted checklist", "classification", "Withheld content")
	officeTemplate := createTemplate(directPack, f.member, "Native office", "document", "Not a whiteboard")
	exec(`SELECT create_entity_with_profile('document',$1,NULL,'Native office body',NULL,NULL,$2,'office_text',
 p_detail=>'{"doc_type":"office_text","role":"standalone"}')`, officeTemplate, f.member)
	exec(`WITH tags AS (
 INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='tags' RETURNING id
), choices AS (
 INSERT INTO choice(choice_set_id,value,created_by)
 SELECT tags.id,v,$2 FROM tags,unnest(ARRAY['Road Map','Road Map guide']) v RETURNING id
) INSERT INTO label(entity_id,value_id) SELECT $1,id FROM choices`, board, f.member)
	var boardBody uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('document',$1,NULL,'Whiteboard body',NULL,NULL,$2,'excalidraw',
 p_detail=>'{"doc_type":"excalidraw","role":"standalone"}')`, board, f.member).Scan(&boardBody))
	exec(`SELECT create_entity_with_profile('post',$1,'starter-callout','Callout body',NULL,NULL,$2,
 p_detail=>'{"content_kind":"text","settings":{},"response_policy":{}}')`, callout, f.member)
	exec(`SELECT create_space_graph($1,NULL,'Template Space Body','{"visibility":"active","parent_rights_policy":"closed"}',NULL,$2)`, space, f.member)
	exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,to_jsonb($3::text),$2 FROM attribute_type WHERE namespace='core' AND name='response_default'`, post, f.member, strings.Repeat("p", 110))
	assistant := createMCPAssistant(t, f)
	exec(`INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.member)
	exec(`INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='navigate_templates'`, f.member)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"template-member": f.member, "template-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	published := discoverMCPTools(t, router, "template-member", "")
	schema := mountedMCPOutput(t, published, "navigate_templates")
	invoke := func(asAssistant bool, args map[string]any) (map[string]any, string, *postPageTrace) {
		t.Helper()
		trace := &postPageTrace{statements: make(map[string]postPageStatement)}
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "navigate_templates", "arguments": args}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(context.WithValue(ctx, postPageTraceKey{}, trace), http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(request))
		req.Header.Set("Authorization", "Bearer template-member")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if asAssistant {
			req.Header.Set("Authorization", "Bearer template-assistant")
			req.Header.Set("X-Alkemio-On-Behalf-Of", f.member.String())
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var wire struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Content, 1, res.Body.String())
		if !wire.Result.IsError {
			assertMCPStructuredResult(t, schema, wire.Result.Content[0].Text, wire.Result.StructuredContent)
		}
		text := wire.Result.Content[0].Text
		if wire.Result.IsError {
			code, errorID, found := strings.Cut(text, " errorId=")
			if args["action"] == "search" {
				require.True(t, found, text)
				require.Equal(t, errorID, res.Header().Get("X-Error-ID"))
				_, err := uuid.Parse(errorID)
				require.NoError(t, err)
			}
			return nil, code, trace
		}
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &data))
		return data, "", trace
	}
	decode := func(args map[string]any) map[string]any {
		t.Helper()
		data, failure, _ := invoke(false, args)
		require.Empty(t, failure)
		return data
	}
	limited, failure, trace := invoke(false, map[string]any{"action": "list", "limit": 1})
	require.Empty(t, failure)
	require.Equal(t, 1, trace.statements["ListMCPTemplateCandidates"].Calls)
	require.Equal(t, 1, trace.statements["ReadSubtreePage"].Calls)
	require.Len(t, limited["innovationPacks"], 1)
	require.Equal(t, directPack.String(), limited["innovationPacks"].([]any)[0].(map[string]any)["id"])
	require.Equal(t, float64(6), limited["innovationPacks"].([]any)[0].(map[string]any)["templates"])
	result := decode(map[string]any{"action": "list", "outputMode": "detailed", "innovationPackId": directPack, "templateType": "whiteboard"})
	require.Equal(t, float64(1), result["totalTemplates"])
	require.Equal(t, strings.Repeat("a", 198)+"🚀", result["templates"].([]any)[0].(map[string]any)["description"])
	semantic := decode(map[string]any{"action": "list", "outputMode": "semantic", "innovationPackId": directPack})
	require.Len(t, semantic["byType"], 6)
	filtered := decode(map[string]any{"action": "list", "outputMode": "semantic", "templateType": "whiteboard"})
	require.Contains(t, filtered["interpretation"], "Filtered to whiteboard templates only")
	require.Contains(t, filtered["interpretation"], "Common tags: Road Map, Road Map guide")
	compact := decode(map[string]any{"action": "list", "templateType": "classification"})
	require.Equal(t, map[string]any{"type": "classification"}, compact["filter"])
	searchArgs := map[string]any{"action": "search", "searchQuery": "rOaD MaP", "limit": 1, "outputMode": "semantic", "innovationPackId": directPack}
	for _, asAssistant := range []bool{false, true} {
		data, refusal, trace := invoke(asAssistant, searchArgs)
		require.Nil(t, data)
		require.Equal(t, "[UNAVAILABLE] Template search is not available yet. List templates or open one by ID.", refusal)
		require.Zero(t, trace.statements["ListMCPTemplateCandidates"].Calls)
		require.Zero(t, trace.statements["ReadSubtreePage"].Calls)
		require.Zero(t, trace.statements["ReadMCPTemplateSection"].Calls)
	}
	// Account READ is public under the current declarations. Restrict the
	// delegated target set to witness a real READ refusal on a listed pack.
	exec(`UPDATE entity_actor_attribute SET authz_delegation_mask=ROW(true,'{}'::authz_privilege[],$3::uuid[],false)::authz_delegation_mask
 WHERE entity_id=$1 AND actor_id=$2`, assistant, f.member, []uuid.UUID{directPack, publicPack})
	for _, id := range []uuid.UUID{uuid.New(), private, unlisted} {
		_, refusal, _ := invoke(true, map[string]any{"action": "list", "innovationPackId": id})
		require.Equal(t, "[FORBIDDEN] Use an address or ID your current account can read.", refusal)
	}
	for _, id := range []uuid.UUID{uuid.New(), withheld, directPack} {
		_, refusal, _ := invoke(true, map[string]any{"action": "details", "templateId": id})
		require.Equal(t, "[FORBIDDEN] Use an address or ID your current account can read.", refusal)
	}
	details := func(id uuid.UUID) map[string]any {
		return decode(map[string]any{"action": "details", "templateId": id})
	}
	require.Equal(t, "classification", details(unlistedTemplate)["type"])
	whiteboardDetail := details(board)["content"].(map[string]any)
	require.Equal(t, false, whiteboardDetail["hasContent"])
	require.NotContains(t, whiteboardDetail, "elements")
	writer := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	storePostCopySnapshot(t, f, writer, boardBody, encodePostCopySnapshot(t, false, nil))
	require.Equal(t, true, details(board)["content"].(map[string]any)["hasContent"])
	_, officeRefusal, _ := invoke(false, map[string]any{"action": "details", "templateId": officeTemplate})
	require.Equal(t, "[FORBIDDEN] Use an address or ID your current account can read.", officeRefusal)
	require.Equal(t, true, details(callout)["content"].(map[string]any)["hasFraming"])
	require.Equal(t, true, details(space)["content"].(map[string]any)["hasCollaboration"])
	require.Equal(t, strings.Repeat("p", 100), details(post)["content"].(map[string]any)["defaultDescriptionPreview"])
	exec(`DELETE FROM entity_attribute WHERE entity_id=$1`, post)
	require.Equal(t, false, details(post)["content"].(map[string]any)["hasDefaultDescription"])
	require.Equal(t, false, details(guide)["content"].(map[string]any)["hasGuidelines"])
	exec(`UPDATE entity_actor_attribute SET authz_delegation_mask=ROW(true,'{}'::authz_privilege[],$3::uuid[],false)::authz_delegation_mask
 WHERE entity_id=$1 AND actor_id=$2`, assistant, f.member, []uuid.UUID{unlistedTemplate})
	masked, failure, _ := invoke(true, map[string]any{"action": "details", "templateId": unlistedTemplate})
	require.Empty(t, failure)
	require.NotContains(t, masked, "innovationPack")
	empty, failure, _ := invoke(true, map[string]any{"action": "list"})
	require.Empty(t, failure)
	require.Equal(t, "No accessible innovation packs found.", empty["message"])
	for _, fault := range []struct {
		statement string
		arguments map[string]any
	}{
		{"ListMCPTemplateCandidates", map[string]any{"action": "list"}},
		{"ReadSubtreePage", map[string]any{"action": "list"}},
		{"ReadSubtreePage", map[string]any{"action": "details", "templateId": post}},
		{"ReadMCPTemplateSection", map[string]any{"action": "details", "templateId": post}},
	} {
		faults.fail.Store(&fault.statement)
		_, refusal, _ := invoke(false, fault.arguments)
		require.Equal(t, "[UNAVAILABLE] Retry the read. If it still fails, give support the error ID.", refusal)
		faults.fail.Store(nil)
	}
	for _, args := range []map[string]any{{"action": "search"}, {"action": "details", "templateId": "bad"}, {"action": "list", "templateType": "unknown"},
		{"action": "list", "limit": 0}, {"action": "search", "searchQuery": "road", "limit": -1}} {
		_, refusal, _ := invoke(false, args)
		require.Contains(t, refusal, "[VALIDATION]")
	}
	assertMCPTemplatePages(t, f, faults, assistant, pack, func(args map[string]any) (map[string]any, *postPageTrace) {
		data, failure, trace := invoke(true, args)
		require.Empty(t, failure)
		return data, trace
	})
}

// A big catalogue: 16 packs of 40 templates, the odd ones withheld from the caller (its delegation names the even packs and
// their templates only). A list page reads limit+1 templates, then twice as many, each round to the end of its last pack,
// until its readable templates fill the page: the packs it shows, the withheld ones between them and at most the rest of
// the last round, never the whole catalogue, and one face read for what it shows (#237).
func assertMCPTemplatePages(t *testing.T, f *documentFixture, faults *templateNavigationTrace, assistant uuid.UUID,
	pack func(owner uuid.UUID, name, scope string, listed bool) uuid.UUID, list func(map[string]any) (map[string]any, *postPageTrace)) {
	t.Helper()
	ctx := t.Context()
	packs := make([]uuid.UUID, 16)
	var readable []uuid.UUID
	for i := range packs {
		packs[i] = pack(f.member, fmt.Sprintf("Catalogue pack %d", i+1), "public", true)
		rows, err := f.pool.Query(ctx, `SELECT create_entity_with_profile('template',$1,NULL,'Catalogue template '||n,NULL,NULL,$2,
 p_detail=>jsonb_build_object('kind','classification','captured_at',now())) FROM generate_series(1,40) n`, packs[i], f.member)
		require.NoError(t, err)
		templates, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		if i%2 == 1 {
			readable = append(append(readable, packs[i]), templates...)
		}
		// newest first: pack 1 leads the catalogue
		_, err = f.pool.Exec(ctx, `UPDATE entity SET created_at=now()+make_interval(mins=>$2::int-$3::int) WHERE id=$1`, packs[i], len(packs), i)
		require.NoError(t, err)
	}
	_, err := f.pool.Exec(ctx, `UPDATE entity_actor_attribute SET authz_delegation_mask=ROW(true,'{}'::authz_privilege[],$3::uuid[],false)::authz_delegation_mask
 WHERE entity_id=$1 AND actor_id=$2`, assistant, f.member, readable)
	require.NoError(t, err)
	var catalogue int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM template`).Scan(&catalogue))
	for _, tc := range []struct {
		limit, read, last int
		shown             []uuid.UUID
	}{{20, 3, 2, packs[1:2]}, {100, 9, 6, []uuid.UUID{packs[1], packs[3], packs[5]}}} {
		data, trace := list(map[string]any{"action": "list", "limit": tc.limit})
		require.Len(t, data["templates"], tc.limit)
		rows := data["innovationPacks"].([]any)
		require.Len(t, rows, len(tc.shown))
		for i, id := range tc.shown {
			require.Equal(t, id.String(), rows[i].(map[string]any)["id"])
			require.Equal(t, float64(40), rows[i].(map[string]any)["templates"], "a shown pack counts all its readable templates")
		}
		candidates, faces := trace.statements["ListMCPTemplateCandidates"], trace.statements["ReadSubtreePage"]
		require.EqualValues(t, tc.read*40, candidates.Rows, "limit %d reads %d packs of 40 templates", tc.limit, tc.read)
		require.Equal(t, 2, candidates.Calls, "limit %d: a round of limit+1 templates, then one of twice as many", tc.limit)
		require.Equal(t, 1, faces.Calls, "one face read for the shown packs")
		t.Logf("navigate_templates list limit %d over %d templates in %d+ packs: %d rounds, %d candidate rows, %d face rows",
			tc.limit, catalogue, len(packs), candidates.Calls, candidates.Rows, faces.Rows)
		// the last round's pack source: read through the pack order index from the last pack, the round's packs and one row
		// to close the order's tie, once
		last := faults.candidates.Load()
		var explain []struct{ Plan mcpPlanNode }
		tx, err := f.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		require.NoError(t, err)
		require.NoError(t, pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: f.member, Effective: f.member}))
		require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+last.SQL, last.Args...).Scan(&explain))
		require.NoError(t, tx.Rollback(ctx))
		var source []mcpPlanNode
		explain[0].Plan.walk(func(node mcpPlanNode) {
			if node.Relation == "entity" && strings.HasPrefix(node.Alias, "pe") && node.Loops > 0 {
				source = append(source, node)
			}
		})
		require.Len(t, source, 1)
		require.Equal(t, float64(1), source[0].Loops)
		require.LessOrEqual(t, source[0].Rows, float64(tc.last+1), "limit %d: a last round of %d packs", tc.limit, tc.last)
		t.Logf("navigate_templates limit %d, last round: %d pack rows from the source, %d loop", tc.limit, int(source[0].Rows), int(source[0].Loops))
	}
}

type mcpPlanNode struct {
	Relation string        `json:"Relation Name"`
	Alias    string        `json:"Alias"`
	Rows     float64       `json:"Actual Rows"`
	Loops    float64       `json:"Actual Loops"`
	Plans    []mcpPlanNode `json:"Plans"`
}

func (n mcpPlanNode) walk(visit func(mcpPlanNode)) {
	visit(n)
	for _, child := range n.Plans {
		child.walk(visit)
	}
}

func TestMCPCreateWhiteboardsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	postControlsStage(t, f)
	ctx := t.Context()
	callout := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["excalidraw"]}`)
	incompatible := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["richtext"]}`)
	var topHandle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.space).Scan(&topHandle))
	var subspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'sub-board','Subspace',
 '{"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)`, f.space, f.admin).Scan(&subspace))
	_, err := f.pool.Exec(ctx, `WITH stage_set AS (
 INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id
) INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'Subspace phase',$2 FROM stage_set`, subspace, f.admin)
	require.NoError(t, err)
	var template, source uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$2,NULL,'Board template',NULL,NULL,$1,
 p_detail=>'{"kind":"document","captured_at":"2026-01-01T00:00:00Z"}')`, f.admin, f.space).Scan(&template))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('document',$1,NULL,'Original board',NULL,NULL,$2,'excalidraw',
 p_detail=>'{"doc_type":"excalidraw","role":"standalone"}')`, template, f.admin).Scan(&source))

	assistant := createMCPAssistant(t, f)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask
 FROM attribute_type WHERE namespace='core' AND name='delegation_grant'`, assistant, f.admin)
	require.NoError(t, err)
	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"create-member": f.member, "create-admin": f.admin, "create-outsider": f.outsider, "create-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	published := discoverMCPTools(t, router, "create-member", "")
	schemas := map[string]*jsonschema.Resolved{
		"create_whiteboard":          mountedMCPOutput(t, published, "create_whiteboard"),
		"create_whiteboard_in_space": mountedMCPOutput(t, published, "create_whiteboard_in_space"),
	}
	invoke := func(token, subject, name string, args map[string]any) (map[string]any, string) {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(wire))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if subject != "" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		var answer struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
			Error struct{ Message string }
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &answer))
		if res.Code == http.StatusUnauthorized {
			return nil, answer.Error.Message
		}
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		require.Len(t, answer.Result.Content, 1, res.Body.String())
		if !answer.Result.IsError {
			assertMCPStructuredResult(t, schemas[name], answer.Result.Content[0].Text, answer.Result.StructuredContent)
		}
		if answer.Result.IsError {
			return nil, answer.Result.Content[0].Text
		}
		var response map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer.Result.Content[0].Text), &response))
		return response, ""
	}
	check := func(response map[string]any, parent, author uuid.UUID, kind, title string) uuid.UUID {
		t.Helper()
		require.Equal(t, true, response["created"])
		board := response["whiteboard"].(map[string]any)
		require.Equal(t, title, board["displayName"])
		require.Equal(t, board["id"], board["nameID"])
		require.Contains(t, board["url"], topHandle)
		id := uuid.MustParse(board["id"].(string))
		var actualParent, actor uuid.UUID
		var titleOnDisk string
		var documentAttached, published, notice bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,e.created_by,p.display_name,d.role='content',
 po.published_at IS NOT NULL AND po.published_by=$2,
 EXISTS(SELECT FROM outbox o WHERE o.aggregate_id=e.id AND o.kind=$3 AND (o.payload->>'notify')::boolean)
 FROM document d JOIN entity child ON child.id=d.id JOIN entity e ON e.id=child.parent_id
 JOIN post po ON po.id=e.id JOIN profile p ON p.entity_id=d.id WHERE d.id=$1`, id, author, kind).
			Scan(&actualParent, &actor, &titleOnDisk, &documentAttached, &published, &notice))
		require.Equal(t, parent, actualParent)
		require.Equal(t, author, actor)
		require.Equal(t, title, titleOnDisk)
		require.True(t, documentAttached)
		require.True(t, published)
		require.True(t, notice)
		return id
	}

	var readKey fixtureMCPKey
	require.Empty(t, f.call(t, f.member, mintFixtureKey, map[string]any{
		"input": map[string]any{"actor": f.member, "name": "Read-only MCP", "scopes": []string{"read"}},
	}, &readKey))
	postArgs := map[string]any{"calloutId": callout, "displayName": "Member board"}
	_, failure := invoke(readKey.MintAPIKey.Plaintext, "", "create_whiteboard", postArgs)
	require.Contains(t, failure, "[FORBIDDEN] Use an API key with tools scope to call a tool. errorId=")
	result, failure := invoke("create-member", "", "create_whiteboard", postArgs)
	require.Empty(t, failure)
	require.Equal(t, callout.String(), result["calloutId"])
	require.NotEmpty(t, result["contributionId"])
	blank := check(result, callout, f.member, "post.response.created.v1", "Member board")
	requireMCPAudit(t, f, "create_whiteboard", &blank, f.member, f.member, "self", "committed")
	var sameTransaction bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.recorded_tx::text::xid=o.xmin AND a.recorded_tx::text::xid=d.xmin
 FROM audit_entry a JOIN document d ON d.id=a.subject_id JOIN entity e ON e.id=d.id
 JOIN outbox o ON o.aggregate_id=e.parent_id AND o.kind='post.response.created.v1'
 WHERE a.category='mcp_agent_write' AND a.subject_id=$1`, blank).Scan(&sameTransaction))
	require.True(t, sameTransaction)
	_, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("document", "Document without a body", map[string]any{}, nil))
	require.Equal(t, []string{"VALIDATION"}, codes, "native post creation still requires a document")
	var blankContent *uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, blank).Scan(&blankContent))
	require.Nil(t, blankContent)
	_, failure = invoke("create-member", "", "create_whiteboard", map[string]any{"calloutId": incompatible, "displayName": "Should refuse"})
	require.Contains(t, failure, "[VALIDATION]")
	for _, target := range []uuid.UUID{callout, uuid.New()} {
		_, failure = invoke("create-outsider", "", "create_whiteboard", map[string]any{"calloutId": target, "displayName": "Unavailable board"})
		require.Contains(t, failure, "[FORBIDDEN] Choose a target you can edit and a source you can read. errorId=")
	}

	_, failure = invoke("create-admin", "", "create_whiteboard", map[string]any{"calloutId": f.space, "displayName": "Wrong target kind"})
	require.Contains(t, failure, "[FORBIDDEN]")
	_, failure = invoke("create-admin", "", "create_whiteboard", map[string]any{"displayName": "Missing callout"})
	require.Contains(t, failure, "[VALIDATION]")
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", map[string]any{"spaceId": "nonexistent-fixture", "displayName": "Unknown handle"})
	require.Contains(t, failure, "[FORBIDDEN]")
	brokenRead := "ReadRouteResolution"
	faults.fail.Store(&brokenRead)
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", map[string]any{"spaceId": topHandle, "displayName": "Unavailable handle lookup"})
	faults.fail.Store(nil)
	require.Contains(t, failure, "[UNAVAILABLE]")

	fromTemplate := map[string]any{"spaceId": topHandle, "displayName": "Copy this template", "fromTemplateId": template}
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", fromTemplate)
	require.Contains(t, failure, "[VALIDATION]", "an unsaved template cannot silently create an empty board")
	sourceImage := f.uploaded(t, source, f.admin, "image/png", "template-image")
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, source, sourceImage)
	require.NoError(t, err)
	bound := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	file := storePostCopySnapshot(t, f, bound, source, encodePostCopySnapshot(t, false, []string{sourceImage.String()}))
	brokenSnapshot := "PostCopySnapshots"
	faults.fail.Store(&brokenSnapshot)
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", fromTemplate)
	faults.fail.Store(nil)
	require.Contains(t, failure, "[UNAVAILABLE]")
	result, failure = invoke("create-admin", "", "create_whiteboard_in_space", fromTemplate)
	require.Empty(t, failure)
	require.Equal(t, topHandle, result["spaceId"])
	copied := check(result, f.space, f.admin, "post.published.v1", "Copy this template")
	targetFile, snapshot := readPostCopySnapshot(t, f, bound, copied)
	require.NotEqual(t, file, targetFile)
	copiedImage := uuid.MustParse(decodePostCopySnapshot(t, false, snapshot, 1)[0])
	require.NotEqual(t, sourceImage, copiedImage)
	var sameBlob, copiedOwner bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT old.content_hash=new.content_hash,new.owner_entity_id=$3
 FROM file old,file new WHERE old.id=$1 AND new.id=$2`, sourceImage, copiedImage, copied).Scan(&sameBlob, &copiedOwner))
	require.True(t, sameBlob)
	require.True(t, copiedOwner)

	subspaceArgs := map[string]any{"spaceId": subspace, "displayName": "Subspace board"}
	_, failure = invoke("create-assistant", f.admin.String(), "create_whiteboard_in_space", subspaceArgs)
	require.Contains(t, failure, "[capability_disabled] Enable this tool in the effective actor’s assistant capabilities, then try again. errorId=")
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='create_whiteboard_in_space'`, f.admin)
	require.NoError(t, err)
	result, failure = invoke("create-assistant", f.admin.String(), "create_whiteboard_in_space", subspaceArgs)
	require.Empty(t, failure)
	delegated := check(result, subspace, f.admin, "post.published.v1", "Subspace board")
	requireMCPAudit(t, f, "create_whiteboard_in_space", &delegated, assistant, f.admin, "service", "committed")
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'audit-reader')`, f.admin)
	require.NoError(t, err)
	// The audit read keeps ordinary actor-face visibility, so admit the assistant's face in this fixture.
	_, err = f.pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ_META',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='registered' ORDER BY c.id LIMIT 1`, assistant)
	require.NoError(t, err)
	for _, witness := range []struct {
		subject, requester, effective uuid.UUID
		action, role                  string
	}{
		{blank, f.member, f.member, "create_whiteboard", "self"},
		{delegated, assistant, f.admin, "create_whiteboard_in_space", "service"},
	} {
		var auditPage struct {
			AuditEntries struct {
				Edges []struct {
					Node struct {
						Action, InitiatorRole, Outcome string
						SubjectID                      uuid.UUID
						Initiator, EffectiveActor      struct{ ID uuid.UUID }
						Payload                        map[string]any
					}
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, `query($subject:UUID){auditEntries(subject:$subject,category:"mcp_agent_write"){
 edges{node{action subjectId initiator{id} effectiveActor{id} initiatorRole outcome payload}}}}`,
			map[string]any{"subject": witness.subject}, &auditPage))
		require.Len(t, auditPage.AuditEntries.Edges, 1)
		node := auditPage.AuditEntries.Edges[0].Node
		require.Equal(t, witness.action, node.Action)
		require.Equal(t, witness.subject, node.SubjectID)
		require.NotNil(t, node.Initiator, witness.action)
		require.NotNil(t, node.EffectiveActor, witness.action)
		require.Equal(t, witness.requester, node.Initiator.ID)
		require.Equal(t, witness.effective, node.EffectiveActor.ID)
		require.Equal(t, witness.role, node.InitiatorRole)
		require.Equal(t, "committed", node.Outcome)
		require.Empty(t, node.Payload)
	}

	var noticesBefore int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='post.published.v1'`).Scan(&noticesBefore))
	refuse := "AttachDocumentContent"
	faults.fail.Store(&refuse)
	fromTemplate["displayName"] = "Failed attachment left no post"
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", fromTemplate)
	faults.fail.Store(nil)
	require.Contains(t, failure, "[UNAVAILABLE]")
	var leaked int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name=$1`, fromTemplate["displayName"]).Scan(&leaked))
	require.Zero(t, leaked)
	var noticesAfter int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='post.published.v1'`).Scan(&noticesAfter))
	require.Equal(t, noticesBefore, noticesAfter)

	for _, args := range []map[string]any{
		{"spaceId": topHandle, "displayName": "🚀"},
		{"spaceId": "/", "displayName": "Broken handle"},
		{"spaceId": topHandle, "displayName": "Reject legacy scene", "scene": map[string]any{}},
	} {
		_, failure := invoke("create-admin", "", "create_whiteboard_in_space", args)
		require.Contains(t, failure, "[VALIDATION]")
	}
	blockMCPAudit(t, f)
	const auditFailedTitle = "Failed audit left no board"
	_, failure = invoke("create-admin", "", "create_whiteboard_in_space", map[string]any{"spaceId": subspace, "displayName": auditFailedTitle})
	require.Contains(t, failure, "[UNAVAILABLE]")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name=$1`, auditFailedTitle).Scan(&leaked))
	require.Zero(t, leaked)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='post.published.v1'`).Scan(&noticesAfter))
	require.Equal(t, noticesBefore, noticesAfter, "the board and its outbox fact roll back with the audit")
}

func TestMCPAnalyzeAuditLogOverHTTP(t *testing.T) {
	t.Parallel()
	trace := &mcpChoiceTrace{}
	f := newDocumentFixture(t, trace)
	ctx := t.Context()
	assistant := createMCPAssistant(t, f)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'audit-reader'),($2,platform_id(),'operations-admin')`, f.member, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],NULL::uuid[],false)::authz_delegation_mask
 FROM attribute_type WHERE namespace='core' AND name='delegation_grant'`, assistant, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='analyze_audit_log'`, f.member)
	require.NoError(t, err)
	older := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	newer := older.AddDate(0, 0, 1)
	_, err = f.pool.Exec(ctx, `INSERT INTO audit_entry(category,action,subject_id,initiator_id,initiator_role,outcome,payload,created_at)
 SELECT 'platform_operations','fixture',$1::uuid,$2::uuid,'service','completed',jsonb_build_object('sequence',g),$3::timestamptz+make_interval(secs=>g)
 FROM generate_series(1,203) g
 UNION ALL SELECT 'authentication','fixture',$1::uuid,$2::uuid,'platform_admin','second_factor_reset_failed','{"reason":"test"}',$4::timestamptz
 UNION ALL SELECT 'authentication','fixture',$2::uuid,$2::uuid,NULL,'refused','{}',$4::timestamptz
 UNION ALL SELECT 'authentication','fixture',$2::uuid,$2::uuid,'system','not_a_declared_failure','{}',$4::timestamptz
 UNION ALL SELECT 'email_change','fixture',$1::uuid,$2::uuid,'self','failed',
 '{"old_email":"before@example.test","new_email":"after@example.test","oldEmail":"alias@example.test","newEmail":"unparseable","failure_reason":"conflict"}',$4::timestamptz + interval '1 second'`,
		f.outsider, f.admin, older, newer)
	require.NoError(t, err)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"audit-reader": f.member, "audit-operator": f.admin, "audit-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	published := discoverMCPTools(t, router, "audit-reader", "")
	schema := mountedMCPOutput(t, published, "analyze_audit_log")
	invoke := func(token, subject string, args map[string]any) (string, bool) {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "analyze_audit_log", "arguments": args}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(wire))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if subject != "" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", subject)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var answer struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &answer))
		require.Len(t, answer.Result.Content, 1, res.Body.String())
		if !answer.Result.IsError {
			assertMCPStructuredResult(t, schema, answer.Result.Content[0].Text, answer.Result.StructuredContent)
		}
		return answer.Result.Content[0].Text, answer.Result.IsError
	}
	read := func(token, subject string, args map[string]any) map[string]any {
		t.Helper()
		start := trace.audits.Load()
		text, failed := invoke(token, subject, args)
		require.False(t, failed, text)
		require.Equal(t, start+1, trace.audits.Load(), "one canonical audit statement")
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &result))
		return result
	}
	summaryInput := map[string]any{"action": "summary"}
	summary := read("audit-reader", "", summaryInput)
	require.Equal(t, map[string]any{"entries": float64(206), "uniqueSubjects": float64(2), "anomalies": float64(2)}, summary["totals"])
	require.Equal(t, map[string]any{"authentication": float64(3), "platform_operations": float64(203)}, summary["byCategory"])
	require.Equal(t, map[string]any{older.Format(time.DateOnly): float64(203), newer.Format(time.DateOnly): float64(3)}, summary["timeline"])
	require.Equal(t, float64(1), summary["byInitiatorRole"].(map[string]any)["null"])
	require.Contains(t, summary["interpretation"].([]any)[1], "2 entries flagged")
	require.NotContains(t, fmt.Sprint(summary), "@")
	delegated := read("audit-assistant", f.member.String(), summaryInput)
	require.Equal(t, summary["totals"], delegated["totals"])
	for _, args := range []map[string]any{summaryInput, {"action": "user_history", "subjectUserId": f.outsider}} {
		text, failed := invoke("audit-operator", "", args)
		require.True(t, failed)
		require.Contains(t, text, "[FORBIDDEN] Use an account that can read the platform audit log. errorId=")
	}

	empty := read("audit-reader", "", map[string]any{"action": "summary", "windowDays": 1000, "category": "email_change"})
	require.Equal(t, float64(1000), empty["window"].(map[string]any)["days"], "a window above the old 365 days is the window asked (#237)")
	require.Equal(t, float64(0), empty["totals"].(map[string]any)["entries"])
	require.Contains(t, empty["interpretation"].([]any)[1], "No failure")
	historyInput := map[string]any{"action": "user_history", "subjectUserId": f.outsider, "limit": 999}
	history := read("audit-reader", "", historyInput)
	require.Equal(t, float64(205), history["total"])
	require.Equal(t, float64(205), history["returned"], "999 asks above the old 200: every entry up to the 500 maximum (#237)")
	require.Equal(t, false, history["truncated"])
	first := history["entries"].([]any)[0].(map[string]any)
	require.Equal(t, "email_change", first["category"])
	require.Equal(t, "conflict", first["failureReason"])
	require.Equal(t, true, first["isAnomaly"])
	require.NotContains(t, first, "details")
	for _, limit := range []any{0, -1, 0.5} {
		text, failed := invoke("audit-reader", "", map[string]any{"action": "user_history", "subjectUserId": f.outsider, "limit": limit})
		require.True(t, failed)
		require.Contains(t, text, "[VALIDATION]", "a size below one is invalid")
	}
	historyInput["includeDetails"], historyInput["category"], historyInput["limit"] = true, "email_change", 1
	history = read("audit-reader", "", historyInput)
	require.Equal(t, false, history["truncated"])
	details := history["entries"].([]any)[0].(map[string]any)["details"].(map[string]any)
	for _, key := range []string{"old_email", "new_email", "oldEmail", "newEmail"} {
		require.Contains(t, details, key)
		require.Nil(t, details[key])
	}
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.member)
	require.NoError(t, err)
	history = read("audit-reader", "", historyInput)
	details = history["entries"].([]any)[0].(map[string]any)["details"].(map[string]any)
	require.Equal(t, "***@example.test", details["old_email"])
	require.Equal(t, "***@example.test", details["new_email"])
	require.Equal(t, "***@example.test", details["oldEmail"])
	require.Equal(t, "***", details["newEmail"])
	_, err = f.pool.Exec(ctx, `UPDATE audit_entry SET payload = payload || '{"oldEmail":{"invalid":"address"}}'::jsonb WHERE category='email_change' AND subject_id=$1`, f.outsider)
	require.NoError(t, err)
	text, failed := invoke("audit-reader", "", historyInput)
	require.True(t, failed)
	require.Contains(t, text, "[UNAVAILABLE]")
	for _, id := range []uuid.UUID{uuid.New(), f.member} {
		history = read("audit-reader", "", map[string]any{"action": "user_history", "subjectUserId": id})
		require.Empty(t, history["entries"])
		require.Equal(t, float64(0), history["total"])
	}

	for _, args := range []map[string]any{{}, {"action": "user_history"}, {"action": "summary", "extra": true}} {
		text, failed := invoke("audit-reader", "", args)
		require.True(t, failed)
		require.Contains(t, text, "[VALIDATION]")
	}
	breakQuery := "AuditEntriesPage"
	trace.fail.Store(&breakQuery)
	for _, args := range []map[string]any{summaryInput, historyInput} {
		text, failed := invoke("audit-reader", "", args)
		require.True(t, failed)
		require.Contains(t, text, "[UNAVAILABLE]")
	}
}
