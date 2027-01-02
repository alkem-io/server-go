package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixRoomTagsUseOwnReadableRoomAndSelectSlidingLists(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	writer, peer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, writer), app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "tags.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.ConversationStrictRoutes(store, nil)(r)
		routes.ConversationPeekRoutes(store)(r)
		routes.Sliding(r, store, nil, nil)
	})
	request := func(actor uuid.UUID, method, path, body string, status int) []byte {
		t.Helper()
		actorCtx := conversationCreateActor(ctx, actor)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = "tags-fixture"
		actorCtx = app.WithMessageIdentity(actorCtx, identity)
		actorCtx = matrixclient.WithSession(actorCtx, matrixclient.Session{ActorID: actor, DeviceID: identity.DeviceID, Authority: identity.Authority})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(actorCtx, method, "/_matrix/client"+path, strings.NewReader(body)))
		require.Equal(t, status, w.Code, "%s: %s", path, w.Body)
		return w.Body.Bytes()
	}
	tagPath := func(actor, target uuid.UUID) string {
		return "/v3/user/" + url.PathEscape(ids.User(actor)) + "/rooms/" + url.PathEscape(ids.Room(target)) + "/tags"
	}
	authorTags := tagPath(writer, room)
	request(writer, http.MethodPut, tagPath(peer, room)+"/m.favourite", "{}", http.StatusForbidden)
	request(outsider, http.MethodGet, tagPath(outsider, room), "", http.StatusForbidden)
	request(writer, http.MethodGet, tagPath(writer, writer), "", http.StatusForbidden)
	request(writer, http.MethodPut, authorTags+"/m.favourite", `{"order":null}`, http.StatusBadRequest)
	request(writer, http.MethodPut, authorTags+"/m.favourite", `{"order":2}`, http.StatusBadRequest)
	request(writer, http.MethodPut, authorTags+"/m.favourite", `{"order":0.2}`, http.StatusOK)
	request(writer, http.MethodPut, authorTags+"/u.project", "{}", http.StatusOK)
	require.JSONEq(t, `{"tags":{"m.favourite":{"order":0.2},"u.project":{}}}`,
		string(request(writer, http.MethodGet, authorTags, "", http.StatusOK)))
	require.JSONEq(t, `{"tags":{}}`, string(request(peer, http.MethodGet, tagPath(peer, room), "", http.StatusOK)))

	classic := request(writer, http.MethodGet, "/v3/sync", "", http.StatusOK)
	require.Contains(t, string(classic), `"type":"m.tag"`)
	require.NotContains(t, string(request(peer, http.MethodGet, "/v3/sync", "", http.StatusOK)), `"type":"m.tag"`)

	const sliding = "/unstable/org.matrix.simplified_msc3575/sync"
	body := fmt.Sprintf(`{"conn_id":"tags","lists":{"fav":{"ranges":[[0,9]],"filters":{"tags":["m.favourite"]}}},"room_subscriptions":{%q:{}},"extensions":{"account_data":{"enabled":true}}}`, ids.Room(room))
	type slidingTagsReply struct {
		Pos        string `json:"pos"`
		Lists      map[string]struct{ Count int }
		Extensions struct {
			AccountData struct {
				Rooms  map[string][]json.RawMessage
				Global []json.RawMessage
			} `json:"account_data"`
		}
	}
	roomID := ids.Room(room)
	rulePath := "/v3/pushrules/global/override/" + url.PathEscape(roomID)
	readRule := func() string {
		t.Helper()
		var rules struct {
			Global struct{ Override []json.RawMessage }
		}
		raw := request(writer, http.MethodGet, "/v3/pushrules/", "", http.StatusOK)
		require.NoError(t, json.Unmarshal(raw, &rules))
		for _, rule := range rules.Global.Override {
			if strings.Contains(string(rule), fmt.Sprintf(`"rule_id":%q`, roomID)) {
				return string(rule)
			}
		}
		return ""
	}
	elementWeb := fmt.Sprintf(`{"actions":["dont_notify"],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID)
	elementX := strings.Replace(elementWeb, `"dont_notify"`, "", 1)
	request(outsider, http.MethodPut, rulePath, elementWeb, http.StatusForbidden)
	request(writer, http.MethodPut, rulePath, strings.Replace(elementWeb, "dont_notify", "notify", 1), http.StatusMethodNotAllowed)
	// A mute's actions are read by the one action parser: an unknown action is no mute, a silent tweak is one.
	request(writer, http.MethodPut, rulePath, strings.Replace(elementWeb, `"dont_notify"`, `"coalesce"`, 1), http.StatusBadRequest)
	require.Empty(t, readRule())
	request(writer, http.MethodPut, rulePath, strings.Replace(elementWeb, `"dont_notify"`, `{"set_tweak":"highlight","value":false}`, 1), http.StatusOK)
	require.NotEmpty(t, readRule())
	request(writer, http.MethodDelete, rulePath, "", http.StatusOK)
	roomRule := "/v3/pushrules/global/room/" + url.PathEscape(roomID) // mentions only, beside the mute (#375)
	request(writer, http.MethodPut, roomRule, `{"actions":["coalesce"]}`, http.StatusBadRequest)
	// A room rule's body is its actions: conditions or a pattern it would not keep are refused, not dropped.
	request(writer, http.MethodPut, roomRule, fmt.Sprintf(`{"actions":[],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID), http.StatusBadRequest)
	request(writer, http.MethodPut, roomRule, `{"actions":[],"pattern":"launch"}`, http.StatusBadRequest)
	request(writer, http.MethodGet, roomRule, "", http.StatusNotFound) // an unknown action stores nothing
	request(writer, http.MethodPut, roomRule, `{"actions":[]}`, http.StatusOK)
	require.JSONEq(t, `{"rule_id":"`+roomID+`","default":false,"enabled":true,"actions":[]}`, string(request(writer, http.MethodGet, roomRule, "", http.StatusOK)))
	request(writer, http.MethodDelete, roomRule, "", http.StatusOK)
	request(writer, http.MethodDelete, roomRule, "", http.StatusNotFound)
	request(writer, http.MethodDelete, "/v3/pushrules/global/override/.m.rule.master", "", http.StatusMethodNotAllowed)
	request(writer, http.MethodPut, rulePath+"/enabled", `{"enabled":false}`, http.StatusMethodNotAllowed)
	request(writer, http.MethodPut, rulePath+"/actions", `{"actions":["notify"]}`, http.StatusMethodNotAllowed)
	request(writer, http.MethodGet, rulePath, "", http.StatusNotFound)
	request(writer, http.MethodPut, rulePath, elementWeb, http.StatusOK)
	rule := fmt.Sprintf(`{"rule_id":%q,"default":false,"enabled":true,"actions":[],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID, roomID)
	require.JSONEq(t, rule, readRule())
	require.Contains(t, string(request(writer, http.MethodGet, "/v3/pushrules/", "", http.StatusOK)), `".m.rule.room_one_to_one"`)
	require.NotContains(t, string(request(peer, http.MethodGet, "/v3/pushrules/", "", http.StatusOK)), roomID)
	require.NotContains(t, string(request(writer, http.MethodGet, authorTags, "", http.StatusOK)), app.InternalRoomTagPrefix,
		"Core's own tags never reach the wire (#453)")
	var classicPos struct {
		NextBatch string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(classic, &classicPos))
	classic = request(writer, http.MethodGet, "/v3/sync?since="+url.QueryEscape(classicPos.NextBatch), "", http.StatusOK)
	require.Contains(t, string(classic), `"type":"m.push_rules"`)
	require.Contains(t, string(classic), `"rule_id":"`+roomID+`"`)
	var initial slidingTagsReply
	require.NoError(t, json.Unmarshal(request(writer, http.MethodPost, sliding, body, http.StatusOK), &initial))
	require.Equal(t, 1, initial.Lists["fav"].Count)
	require.Len(t, initial.Extensions.AccountData.Rooms[ids.Room(room)], 1)

	global, err := json.Marshal(initial.Extensions.AccountData.Global)
	require.NoError(t, err)
	require.Contains(t, string(global), `"rule_id":"`+roomID+`"`)
	request(writer, http.MethodDelete, rulePath, "", http.StatusOK)
	request(writer, http.MethodDelete, rulePath, "", http.StatusNotFound)
	require.Empty(t, readRule())
	request(writer, http.MethodPut, rulePath, elementX, http.StatusOK)
	require.JSONEq(t, rule, readRule())
	request(writer, http.MethodDelete, rulePath, "", http.StatusOK)
	request(writer, http.MethodPut, authorTags+"/"+app.MatrixMutedTag, "{}", http.StatusBadRequest) // a push rule, not a client tag (#453)
	require.Empty(t, readRule())
	request(writer, http.MethodDelete, authorTags+"/m.favourite", "", http.StatusOK)
	request(writer, http.MethodDelete, authorTags+"/u.project", "", http.StatusOK)
	var next slidingTagsReply
	require.NoError(t, json.Unmarshal(request(writer, http.MethodPost, sliding+"?pos="+url.QueryEscape(initial.Pos), body, http.StatusOK), &next))
	require.Zero(t, next.Lists["fav"].Count)
	require.Len(t, next.Extensions.AccountData.Rooms[ids.Room(room)], 1)
	require.JSONEq(t, `{"type":"m.tag","content":{"tags":{}}}`, string(next.Extensions.AccountData.Rooms[ids.Room(room)][0]))

	// Losing room READ hides an already stored tag in both the direct and sync reads, and stops new tags; the actor can still remove their own.
	request(writer, http.MethodPut, authorTags+"/u.project", "{}", http.StatusOK)
	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, writer, room)
	require.NoError(t, err)
	request(writer, http.MethodGet, authorTags, "", http.StatusForbidden)
	request(writer, http.MethodPut, authorTags+"/u.other", "{}", http.StatusForbidden)
	request(writer, http.MethodDelete, authorTags+"/u.project", "", http.StatusOK) // a tag the actor holds goes with the access
	require.NotContains(t, string(request(writer, http.MethodGet, "/v3/sync", "", http.StatusOK)), `"u.project"`)
}
