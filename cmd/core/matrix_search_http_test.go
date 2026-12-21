package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/testkit"
)

func testMatrixSearch(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, matrix *matrixRuntime,
	router http.Handler, system, member, peer, outsider uuid.UUID) {
	t.Helper()
	t.Run("Matrix message search through the admitted gateway", func(t *testing.T) {
		endpoint := config.IntegrationElasticsearchURL()
		require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
		prefix := "matrix-" + uuid.NewString()
		index := newSearchIndex(t, endpoint, prefix)
		matrix.search.Index = index.Index
		t.Cleanup(func() { matrix.search.Index = nil })
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
		room := convRoom(t, pool, member, peer, false)
		hidden := convRoom(t, pool, peer, outsider, false)
		term := "matrix" + strings.ReplaceAll(uuid.NewString(), "-", "")
		hiddenResult := convImportedText(t, pool, hidden, outsider, 1003, term)
		for ts := int64(994); ts < 1000; ts++ {
			convImportedText(t, pool, room, member, ts, "earlier talk")
		}
		first := convImportedText(t, pool, room, member, 1000, term+" first")
		second := convImportedText(t, pool, room, member, 1001, term+" second")
		comments := peekForumRoom(t, pool, member)
		commentTerm := "forum" + strings.ReplaceAll(uuid.NewString(), "-", "")
		comment := convImportedText(t, pool, comments, member, 1002, commentTerm)
		declared, err := store.SearchDeclarations(ctx)
		require.NoError(t, err)
		worker := search.New(search.Deps{Index: index.Index, Store: store, Declarations: declared, QueueBackfill: func(context.Context) error { return nil }})
		var sample convRequestSample
		call := func(method, path, body string, status int, bearer ...string) string {
			t.Helper()
			sample = convRequestSample{}
			req := httptest.NewRequestWithContext(context.WithValue(t.Context(), convRequestSampleKey{}, &sample), method, "/_matrix/client/v3"+path, strings.NewReader(body))
			token := "hosted-token"
			if len(bearer) != 0 {
				token = bearer[0]
			}
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, status, w.Code, w.Body.String())
			return w.Body.String()
		}
		index.raw(ctx, http.MethodDelete, "/_alias/"+prefix+"-entities")
		const validSearch = `{"search_categories":{"room_events":{"search_term":"matrix"}}}`
		require.Contains(t, call(http.MethodPost, "/search", validSearch, http.StatusServiceUnavailable), "message search unavailable")
		require.Contains(t, call(http.MethodPost, "/search", "{", http.StatusBadRequest), "M_BAD_JSON")
		require.Contains(t, call(http.MethodPost, "/search", "{}", http.StatusBadRequest), "M_INVALID_PARAM")
		require.NoError(t, worker.Handle(ctx, app.OutboxMessage{Kind: app.SearchReindexKind}))
		index.raw(ctx, http.MethodPost, "/_refresh")
		type searchPage struct {
			Results []json.RawMessage `json:"results"`
			Count   int               `json:"count"`
			Next    string            `json:"next_batch"`
		}
		searchBody := func(query string, selected ...uuid.UUID) string {
			t.Helper()
			ids := matrixclient.MatrixIDs{Server: "platform.test"}
			filter := map[string]any{"limit": 1}
			if len(selected) != 0 {
				filter["rooms"] = []string{ids.Room(selected[0])}
			}
			input := map[string]any{"search_categories": map[string]any{"room_events": map[string]any{
				"search_term": query, "order_by": "recent", "filter": filter,
				"event_context": map[string]any{"before_limit": 1, "after_limit": 1, "include_profile": true},
			}}}
			body, err := json.Marshal(input)
			require.NoError(t, err)
			return string(body)
		}
		lookup := func(query, cursor string, selected ...uuid.UUID) searchPage {
			t.Helper()
			var result struct {
				Categories struct {
					Room searchPage `json:"room_events"`
				} `json:"search_categories"`
			}
			require.NoError(t, json.Unmarshal([]byte(call(http.MethodPost, "/search?next_batch="+url.QueryEscape(cursor), searchBody(query, selected...), http.StatusOK)), &result))
			return result.Categories.Room
		}
		commentPage := lookup(commentTerm, "", comments)
		require.Equal(t, 1, commentPage.Count)
		require.Len(t, commentPage.Results, 1)
		require.Contains(t, string(commentPage.Results[0]), matrixclient.Event(comment))
		require.Zero(t, lookup(commentTerm, "").Count, "a search without a room filter covers the chats, not the content rooms")
		page := lookup(term, "")
		const maxMatrixSearchSends = 17 // include_profile adds one set read of the returned senders' faces
		firstSends := sample.sends
		require.LessOrEqual(t, firstSends, maxMatrixSearchSends)
		require.Equal(t, 2, page.Count)
		require.Len(t, page.Results, 1)
		require.Contains(t, string(page.Results[0]), matrixclient.Event(second))
		require.Contains(t, string(page.Results[0]), matrixclient.Event(first), "same-room context")
		require.NotContains(t, string(page.Results[0]), matrixclient.Event(hiddenResult))
		require.NotEmpty(t, page.Next)
		require.Contains(t, call(http.MethodPost, "/search?next_batch="+url.QueryEscape(page.Next), searchBody(term), http.StatusBadRequest, "outsider-token"), "M_INVALID_PARAM")
		require.Zero(t, lookup(term, "", hidden).Count)
		continued := lookup(term, page.Next)
		require.Len(t, continued.Results, 1)
		require.Equal(t, 2, continued.Count, "a continuation still counts what it already returned")
		require.Empty(t, continued.Next)
		require.Equal(t, firstSends, sample.sends, "continuation uses the same SQL sends")
		for i := 0; i < testkit.BudgetWarmups+testkit.BudgetMeasurements; i++ {
			require.Equal(t, 2, lookup(term, "").Count)
			require.Equal(t, firstSends, sample.sends, "warm search sends")
		}
		t.Logf("warm Matrix search: %d SQL sends including admission and transaction controls", firstSends)

		ids := matrixclient.MatrixIDs{Server: "platform.test"}
		var memberName string
		require.NoError(t, pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, member).Scan(&memberName))
		type searchContext struct {
			Before   []json.RawMessage `json:"events_before"`
			Profiles map[string]struct {
				Name string `json:"displayname"`
			} `json:"profile_info"`
		}
		// The newest hit's context under one event_context request; "" omits the member.
		contextOf := func(eventContext string) *searchContext {
			t.Helper()
			body := fmt.Sprintf(`{"search_categories":{"room_events":{"search_term":%q%s}}}`, term, eventContext)
			var result struct {
				Categories struct {
					Room struct {
						Results []struct {
							Context *searchContext `json:"context"`
						} `json:"results"`
					} `json:"room_events"`
				} `json:"search_categories"`
			}
			require.NoError(t, json.Unmarshal([]byte(call(http.MethodPost, "/search", body, http.StatusOK)), &result))
			require.Len(t, result.Categories.Room.Results, 2)
			return result.Categories.Room.Results[0].Context
		}
		require.Nil(t, contextOf(""), "no event_context, no context")
		defaulted := contextOf(`,"event_context":{}`)
		require.Len(t, defaulted.Before, 5, "an omitted limit is the Matrix default")
		require.Nil(t, defaulted.Profiles)
		bare := contextOf(`,"event_context":{"before_limit":0,"after_limit":0,"include_profile":true}`)
		require.Empty(t, bare.Before, "an explicit zero stays zero")
		require.Len(t, bare.Profiles, 1)
		require.Equal(t, memberName, bare.Profiles[ids.User(member)].Name)
		roomPath := "/rooms/" + url.PathEscape(ids.Room(room))
		edit := fmt.Sprintf(`{"msgtype":"m.text","body":"updated","m.new_content":{"msgtype":"m.text","body":"updated"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, matrixclient.Event(second))
		edited := mediaStackField(t, []byte(call(http.MethodPut, roomPath+"/send/m.room.message/search-edit", edit, http.StatusOK)), "event_id")
		require.Equal(t, 1, lookup(term, "").Count, "stale match fails the revision check")
		call(http.MethodPut, roomPath+"/redact/"+url.PathEscape(matrixclient.Event(first))+"/search-redact", `{}`, http.StatusOK)
		require.Zero(t, lookup(term, "").Count, "redaction withholds the hit before indexing catches up")
		reconcileFact := func(kind string) {
			t.Helper()
			fact := app.OutboxMessage{Kind: kind, AggregateID: room}
			require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE kind=$1 AND aggregate_id=$2 ORDER BY id DESC LIMIT 1`, kind, room).Scan(&fact.Payload))
			targets, err := search.Keys(fact)
			require.NoError(t, err)
			failed, err := worker.Reconcile(ctx, targets)
			require.NoError(t, err)
			require.Empty(t, failed)
		}
		reconcileFact(app.NativeMessageTextChangedKind)
		reconcileFact("chat.message.changed.v1")
		index.raw(ctx, http.MethodPost, "/_refresh")
		require.Equal(t, 1, lookup("updated", "", room).Count)
		require.Zero(t, lookup(term, "", room).Count, "both transactional facts updated the index")

		call(http.MethodPut, roomPath+"/redact/"+url.PathEscape(edited)+"/search-redact-edit", `{}`, http.StatusOK)
		require.Zero(t, lookup("updated", "", room).Count, "redacted edit is immediately withheld")
		reconcileFact(app.NativeMessageTextChangedKind)
		index.raw(ctx, http.MethodPost, "/_refresh")
		require.Equal(t, 1, lookup(term, "", room).Count, "restored original matches again after edit redaction")

		_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, member, room)
		require.NoError(t, err)
		require.Zero(t, lookup(term, page.Next).Count, "losing READ withholds further pages")
		require.Zero(t, lookup("updated", "", room).Count)
	})
}
