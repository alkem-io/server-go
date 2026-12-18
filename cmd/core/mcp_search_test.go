package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/secretbox"
)

func TestMCPSearchOverHTTP(t *testing.T) {
	t.Parallel()
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	prefix := "mcp-search-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	index := newSearchIndex(t, endpoint, prefix)
	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	var services *app.Services
	var store *postgres.Store
	f := newFileFixture(t, func(s *app.Services, st *postgres.Store) {
		services, store = s, st
		s.Search.Index, s.Search.CursorKey = index.Index, key
	})
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	token := "catalogue" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_, err = f.pool.Exec(ctx, "UPDATE profile SET display_name=$2 WHERE entity_id=$1", f.post, token+" callout")
	require.NoError(t, err)
	createPack := func(owner uuid.UUID, listed bool, discovery string) (pack uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_pack(id,listed,discovery_scope)
 SELECT create_entity_with_profile('innovation_pack',id,NULL,'Search pack',NULL,NULL,$1),$2,$3::discovery_scope
 FROM entity WHERE parent_id=$1 AND entity_type='account' RETURNING id`, owner, listed, discovery).Scan(&pack))
		return pack
	}
	createTemplate := func(parent, owner uuid.UUID, name string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,NULL,$3,NULL,NULL,$2,
 p_detail=>'{"kind":"classification"}')`, parent, owner, name).Scan(&id))
		return id
	}
	pack := createPack(f.admin, true, "direct_link")
	template := createTemplate(pack, f.admin, token+" template")
	second := createTemplate(pack, f.admin, token+" second template")
	unlisted := createPack(f.admin, false, "public")
	createTemplate(unlisted, f.admin, token+" unlisted")
	hidden := createPack(f.outsider, true, "own_organization")
	empty := createPack(f.admin, true, "direct_link")
	createTemplate(hidden, f.outsider, token+" hidden")
	declarations, err := store.SearchDeclarations(ctx)
	require.NoError(t, err)
	worker := search.New(search.Deps{Index: index.Index, Store: store, Declarations: declarations})
	system := app.WithActor(ctx, app.ActorContext{Requester: services.CoreServiceActor, Effective: services.CoreServiceActor})
	require.NoError(t, worker.Handle(system, app.OutboxMessage{Kind: app.SearchReindexKind}))
	ranked := app.SearchCriteria{Terms: []string{token}, Tuples: []app.SearchTuple{{EntityType: "template", Position: "any"}}}
	require.Eventually(t, func() bool {
		hits, err := index.Rank(ctx, ranked)
		return err == nil && len(hits) == 4 // includes both unlisted and delegated-hidden candidates
	}, 5*time.Second, 100*time.Millisecond)

	assistant := createMCPAssistant(t, &documentFixture{store: store, coreActor: services.CoreServiceActor})
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
 SELECT $1,$2,id,'{}',ROW(true,'{}'::authz_privilege[],$3::uuid[],false)::authz_delegation_mask FROM attribute_type
 WHERE namespace='core' AND name='delegation_grant'`, assistant, f.admin, []uuid.UUID{pack, empty, unlisted})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id)
 SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND c.value='navigate_templates'`, f.admin)
	require.NoError(t, err)

	deps := spacesRouterFixture(t)
	auth := middleware.AuthConfig{Bearer: mcpTestBearer{"search-admin": f.admin, "search-outsider": f.outsider, "search-assistant": assistant},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}
	deps.mcp = mcpHandler(deps.cfg, auth, store, services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	tools := discoverMCPTools(t, router, "search-admin", "")
	call := func(t *testing.T, actor, tool string, args map[string]any, out any) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}})
		require.NoError(t, err)
		stats := new(app.SQLStats)
		req := httptest.NewRequestWithContext(app.WithSQLStats(ctx, stats), http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+actor)
		if actor == "search-assistant" {
			req.Header.Set("X-Alkemio-On-Behalf-Of", f.admin.String())
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, req)
		require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		var wire struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &wire))
		require.Len(t, wire.Result.Content, 1)
		result := wire.Result.Content[0].Text
		if wire.Result.IsError {
			require.Empty(t, wire.Result.StructuredContent)
			_, id, found := strings.Cut(result, " errorId=")
			require.True(t, found, result)
			require.Equal(t, reply.Header().Get("X-Error-ID"), id)
			return result
		}
		assertMCPStructuredResult(t, mountedMCPOutput(t, tools, tool), result, wire.Result.StructuredContent)
		if tool == "navigate_templates" {
			sends, _ := stats.Snapshot()
			require.LessOrEqual(t, sends, 7, "template candidate and face reads share the mounted SQL budget")
			require.LessOrEqual(t, stats.Controls(), 6, "template search transaction controls")
			t.Logf("%s template search: %d SQL queries, %d controls", actor, sends, stats.Controls())
		}
		require.NoError(t, json.Unmarshal(wire.Result.StructuredContent, out))
		return ""
	}

	t.Run("ordinary categories and actor verdict", func(t *testing.T) {
		var content struct {
			Terms   []string
			Matches []struct {
				ID, SpaceID, CalloutID uuid.UUID
				Type                   string
			}
		}
		query := map[string]any{"query": token + " one two three four discarded", "limit": 0.5}
		require.Empty(t, call(t, "search-admin", "search_content", query, &content))
		require.Equal(t, []string{token, "one", "two", "three", "four"}, content.Terms)
		require.Len(t, content.Matches, 1)
		require.Equal(t, f.post, content.Matches[0].ID)
		require.Equal(t, f.space, content.Matches[0].SpaceID)
		require.Equal(t, f.post, content.Matches[0].CalloutID)
		require.Equal(t, "callout", content.Matches[0].Type)
		ordinary := f.do(t, f.admin, bucketsDocument, map[string]any{"input": map[string]any{"terms": content.Terms, "size": 1}})
		require.Empty(t, ordinary.Errors)
		var data struct{ Search []searchedBucket }
		require.NoError(t, json.Unmarshal(ordinary.Data, &data))
		require.Len(t, data.Search[1].Hits, 1)
		require.Equal(t, f.post, data.Search[1].Hits[0].Node.ID)
		require.Contains(t, data.Search[1].Hits[0].Matched, token)
		require.Empty(t, call(t, "search-outsider", "search_content", query, &content))
		require.Empty(t, content.Matches)
	})

	t.Run("PDF opens its admitted callout", func(t *testing.T) {
		var document uuid.UUID
		docTerm := token + "pdf"
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,'pdf'),'pdf','content') RETURNING id`,
			f.post, docTerm, f.admin).Scan(&document))
		index.put(t, index.entry(t, ctx, store, document, docTerm, "pdf", "callout"))
		var result struct {
			Matches []struct {
				ID, CalloutID uuid.UUID
				Type, URL     string
			}
		}
		require.Empty(t, call(t, "search-admin", "search_content", map[string]any{"query": docTerm}, &result))
		require.Len(t, result.Matches, 1)
		match := result.Matches[0]
		require.Equal(t, document, match.ID)
		require.Equal(t, f.post, match.CalloutID)
		require.Equal(t, "collabora_document", match.Type)
		reply := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Post{url}}}`, map[string]any{"id": f.post})
		require.Empty(t, reply.Errors)
		var parent struct{ Node struct{ URL string } }
		require.NoError(t, json.Unmarshal(reply.Data, &parent))
		require.NotEmpty(t, parent.Node.URL)
		require.Equal(t, deps.cfg.Identity.PublicBaseURL+parent.Node.URL, match.URL)
	})

	t.Run("template scope and stale pack listing", func(t *testing.T) {
		var result struct {
			TotalMatches   int
			Results        []struct{ ID uuid.UUID }
			Interpretation []string
		}
		args := map[string]any{"action": "search", "searchQuery": token, "templateType": "classification", "outputMode": "semantic"}
		require.Empty(t, call(t, "search-assistant", "navigate_templates", args, &result))
		require.Equal(t, 2, result.TotalMatches)
		require.Len(t, result.Results, 2)
		require.ElementsMatch(t, []uuid.UUID{template, second}, []uuid.UUID{result.Results[0].ID, result.Results[1].ID})
		require.NotEmpty(t, result.Interpretation)
		previous := newSearchIndex(t, endpoint, prefix+"-previous")
		previous.put(t, index.entry(t, ctx, store, f.post, token+" callout", "gallery", "callout"))
		alias := "/_alias/" + prefix + "-entities"
		index.raw(t.Context(), http.MethodDelete, alias)
		require.Contains(t, call(t, "search-admin", "navigate_templates", args, &result), "[UNAVAILABLE]")
		v2 := prefix + "-entities-v2"
		index.rawIndex(t.Context(), http.MethodPut, v2, "")
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
			defer cancel()
			index.rawIndex(cleanup, http.MethodDelete, v2, "")
		})
		index.rawIndex(t.Context(), http.MethodPut, v2, alias)
		require.Contains(t, call(t, "search-assistant", "navigate_templates", args, &result), "[UNAVAILABLE]")
		index.rawIndex(t.Context(), http.MethodDelete, v2, alias)
		previous.raw(t.Context(), http.MethodPut, alias)
		require.Contains(t, call(t, "search-assistant", "navigate_templates", args, &result), "[UNAVAILABLE]")
		var ordinary struct{ Matches []struct{ ID uuid.UUID } }
		require.Empty(t, call(t, "search-admin", "search_content", map[string]any{"query": token}, &ordinary))
		require.Len(t, ordinary.Matches, 1)
		require.Equal(t, f.post, ordinary.Matches[0].ID)
		previous.raw(t.Context(), http.MethodDelete, alias)
		index.raw(t.Context(), http.MethodPut, alias)
		args["innovationPackId"], args["limit"] = pack, 1
		require.Empty(t, call(t, "search-admin", "navigate_templates", args, &result))
		require.Equal(t, 2, result.TotalMatches)
		require.Len(t, result.Results, 1)
		require.Empty(t, call(t, "search-assistant", "navigate_templates", args, &result))
		require.Equal(t, 2, result.TotalMatches)
		require.Len(t, result.Results, 1)
		args["searchQuery"], args["innovationPackId"] = "noindexedmatch"+uuid.NewString(), empty
		require.Empty(t, call(t, "search-assistant", "navigate_templates", args, &result))
		require.Zero(t, result.TotalMatches)
		require.Empty(t, result.Results)
		for _, denied := range []uuid.UUID{uuid.New(), unlisted, hidden} {
			args["innovationPackId"] = denied
			require.Contains(t, call(t, "search-assistant", "navigate_templates", args, &result), "[FORBIDDEN]")
		}
		args["searchQuery"], args["innovationPackId"] = token, pack
		_, err := f.pool.Exec(ctx, "UPDATE innovation_pack SET listed=false WHERE id=$1", pack)
		require.NoError(t, err)
		require.Contains(t, call(t, "search-assistant", "navigate_templates", args, &result), "[FORBIDDEN]")
		delete(args, "innovationPackId")
		require.Empty(t, call(t, "search-assistant", "navigate_templates", args, &result))
		require.Zero(t, result.TotalMatches)
		require.Empty(t, result.Results)
	})
}
