package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixClassicUnreadUsesCurrentRoomAndThreadReceipts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	trace := &profileTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	sender, viewer, other := creationTestActors(t, pool)
	senderCtx := conversationCreateActor(ctx, sender)
	conversations := app.ConversationService{Rooms: store}
	create := func(actors ...uuid.UUID) uuid.UUID {
		t.Helper()
		id, err := conversations.CreateConversation(senderCtx, app.CreateConversationInput{Invitees: actors})
		require.NoError(t, err)
		return id
	}
	room, vacant, hidden := create(viewer, other), create(viewer), create(other)
	write := func(scope, actor uuid.UUID, at int64, root, mention *uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,payload)
 SELECT $1,$2,id,$3,$4,'{"body":"message","refs":{"actors":[],"subjects":[]}}'::jsonb ||
 CASE WHEN $5::uuid IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('mentions', jsonb_build_object('actors',ARRAY[$5::uuid])) END
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, scope, at, actor, root, mention).Scan(&id))
		return id
	}

	rootA, rootB := write(room, sender, 1, nil, nil), write(room, sender, 2, nil, nil)
	whole := write(room, sender, 3, &rootA, nil)
	thread := write(room, sender, 4, &rootA, nil)
	write(room, sender, 5, &rootB, nil)
	main := write(room, sender, 6, nil, nil)
	write(room, sender, 7, &rootA, &viewer)
	write(room, viewer, 8, &rootA, nil)
	write(room, sender, 9, nil, &other)
	redacted := write(room, sender, 10, &rootA, &viewer)
	latest := write(room, sender, 11, &rootB, &viewer)
	write(hidden, sender, 1, nil, &viewer)
	// a notice that names the viewer counts for nothing
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,12,id,$2,jsonb_build_object('body','notice','text_type','notice','refs',jsonb_build_object('actors','[]'::jsonb,'subjects','[]'::jsonb),
  'mentions',jsonb_build_object('actors',ARRAY[$3::uuid]))
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, sender, viewer).Scan(new(uuid.UUID)))

	ids := matrixclient.MatrixIDs{Server: "test.invalid"}
	envelopes := matrixclient.Envelopes{IDs: ids}
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(envelopes)}
	_, err = writer.Redact(senderCtx, app.RedactMessageInput{RoomID: room, MessageID: redacted, TransactionID: "unread-redaction"})
	require.NoError(t, err)
	controls, kinds, err := store.MatrixReadMarks(senderCtx)
	require.NoError(t, err)
	logger := zap.NewNop()
	handler := &matrixclient.StateHandler{Messages: &app.NativeMessageService{Controls: controls}, ReceiptKinds: kinds, IDs: ids, Logger: logger, MaxRequestBytes: 2048}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	sync := &matrixclient.SyncRoutes{Tokens: tokens, Logger: logger, Envelopes: envelopes}
	router := chi.NewRouter()
	matrixclient.Mount(router, matrixclient.RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes: func(r chi.Router) {
			handler.ReadMarkerRoutes(r)
			sync.ConversationStrictRoutes(store, nil)(r)
			sync.ConversationPeekRoutes(store)(r)
		},
	})
	request := func(actor uuid.UUID, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		const device = "unread-device"
		requestCtx := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
		identity := app.MessageIdentity{DeviceID: device, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
		requestCtx = app.WithMessageIdentity(requestCtx, identity)
		requestCtx = matrixclient.WithSession(requestCtx, matrixclient.Session{ActorID: actor, DeviceID: device, Authority: identity.Authority})
		req := httptest.NewRequestWithContext(requestCtx, method, "/_matrix/client/v3"+path, strings.NewReader(body))
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		require.Equal(t, status, out.Code, out.Body.String())
		return out
	}
	roomPath := "/rooms/" + url.PathEscape(ids.Room(room))
	mark := func(actor uuid.UUID, kind string, target uuid.UUID, body string) {
		t.Helper()
		request(actor, http.MethodPost, roomPath+"/receipt/"+kind+"/"+url.PathEscape(matrixclient.Event(target)), body, http.StatusOK)
	}
	mark(viewer, "m.read.private", whole, "{}")
	mark(viewer, "m.read", main, `{"thread_id":"main"}`)
	threadBody := fmt.Sprintf(`{"thread_id":%q}`, matrixclient.Event(rootA))
	mark(viewer, "m.read.private", thread, threadBody)
	mark(viewer, "m.read", whole, threadBody)
	mark(other, "m.read.private", latest, "{}")
	request(viewer, http.MethodPost, roomPath+"/read_markers", fmt.Sprintf(`{"m.fully_read":%q}`, matrixclient.Event(latest)), http.StatusOK)

	type unreadRoom struct {
		Total   app.ConversationUnread            `json:"unread_notifications"`
		Threads map[string]app.ConversationUnread `json:"unread_thread_notifications"`
	}
	var raw string
	pull := func(filter string) unreadRoom {
		t.Helper()
		trace.names = nil
		out := request(viewer, http.MethodGet, "/sync?filter="+url.QueryEscape(filter), "", http.StatusOK)
		raw = out.Body.String()
		var body struct {
			Rooms struct{ Join map[string]unreadRoom }
		}
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &body))
		require.Equal(t, 1, countReadQuery(trace.names, "NativeSyncUnread"), "both readable rooms are one count query")
		require.NotContains(t, body.Rooms.Join, ids.Room(hidden))
		require.Contains(t, body.Rooms.Join, ids.Room(vacant))
		require.Empty(t, body.Rooms.Join[ids.Room(vacant)])
		require.Contains(t, body.Rooms.Join, ids.Room(room))
		return body.Rooms.Join[ids.Room(room)]
	}
	require.Equal(t, unreadRoom{Total: app.ConversationUnread{Notifications: 4, Highlights: 2}}, pull(""))
	require.Contains(t, raw, `"unread_notifications":{"notification_count":4,"highlight_count":2}`, "Matrix spec keys")
	const threadFilter = `{"room":{"timeline":{"limit":0,"unread_thread_notifications":true}}}`
	threaded := unreadRoom{Total: app.ConversationUnread{Notifications: 1}, Threads: map[string]app.ConversationUnread{
		matrixclient.Event(rootA): {Notifications: 1, Highlights: 1},
		matrixclient.Event(rootB): {Notifications: 2, Highlights: 1},
	}}
	require.Equal(t, threaded, pull(threadFilter))
	filterPath := "/user/" + url.PathEscape(ids.User(viewer)) + "/filter"
	saved := request(viewer, http.MethodPost, filterPath, threadFilter, http.StatusOK)
	var filterID map[string]string
	require.NoError(t, json.Unmarshal(saved.Body.Bytes(), &filterID))
	fromSaved := request(viewer, http.MethodGet, filterPath+"/"+url.PathEscape(filterID["filter_id"]), "", http.StatusOK)
	require.Contains(t, fromSaved.Body.String(), `"unread_thread_notifications":true`)
	require.Equal(t, threaded, pull(filterID["filter_id"]))
	// Sliding sync counts thread replies as classic sync does, so both give the room one number.
	sliding := func() app.ConversationUnread {
		t.Helper()
		page, err := store.WithNativeRoster(ReadNativeRosterHolders).ReadConversationSync(conversationCreateActor(ctx, viewer),
			app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, SelectRooms: func([]app.ConversationSyncRoom) map[uuid.UUID]app.ConversationSyncWindow {
				return map[uuid.UUID]app.ConversationSyncWindow{room: {}}
			}})
		require.NoError(t, err)
		require.Len(t, page.Rooms, 1)
		require.Empty(t, page.Rooms[0].UnreadThreads)
		return *page.Rooms[0].Unread
	}
	require.Equal(t, app.ConversationUnread{Notifications: 4, Highlights: 2}, sliding())
	// An unthreaded receipt at the latest thread reply covers every lane, in both syncs.
	mark(viewer, "m.read", latest, "{}")
	require.Equal(t, unreadRoom{}, pull(""))
	cleared := pull(threadFilter)
	require.Zero(t, cleared.Total)
	require.Empty(t, cleared.Threads)
	require.Zero(t, sliding())
	for _, bad := range []string{`"true"`, `null`} {
		filter := `{"room":{"timeline":{"unread_thread_notifications":` + bad + `}}}`
		out := request(viewer, http.MethodGet, "/sync?filter="+url.QueryEscape(filter), "", http.StatusBadRequest)
		require.Contains(t, out.Body.String(), "M_BAD_JSON")
	}
}

// A muted room counts nothing in either sync, as a Matrix server counts a room under a dont_notify override rule, whether
// the mute is the room tag or the standard room override push rule that maps to it.
func TestMatrixMutedRoomCountsNothingInEitherSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	sender, viewer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, sender), app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	mention := func(at int64) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,jsonb_build_object('body','hello','refs',jsonb_build_object('actors','[]'::jsonb,'subjects','[]'::jsonb),
  'mentions',jsonb_build_object('actors',ARRAY[$4::uuid]))
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, at, sender, viewer).Scan(new(uuid.UUID)))
	}
	mention(1)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "muted.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.ConversationStrictRoutes(store, nil)(r)
		routes.Sliding(r, store, nil, nil)
	})
	request := func(method, path, body string) []byte {
		t.Helper()
		actorCtx := conversationCreateActor(ctx, viewer)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = "muted-fixture"
		actorCtx = app.WithMessageIdentity(actorCtx, identity)
		actorCtx = matrixclient.WithSession(actorCtx, matrixclient.Session{ActorID: viewer, DeviceID: identity.DeviceID, Authority: identity.Authority})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(actorCtx, method, "/_matrix/client"+path, strings.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
		return w.Body.Bytes()
	}
	roomID := ids.Room(room)
	counts := func() (classic, sliding app.ConversationUnread) {
		t.Helper()
		var full struct {
			Rooms struct {
				Join map[string]struct {
					Unread app.ConversationUnread `json:"unread_notifications"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/sync", ""), &full))
		require.Contains(t, full.Rooms.Join, roomID)
		var window struct {
			Rooms map[string]app.ConversationUnread
		}
		body := fmt.Sprintf(`{"conn_id":"muted","room_subscriptions":{%q:{}}}`, roomID)
		require.NoError(t, json.Unmarshal(request(http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync", body), &window))
		require.Contains(t, window.Rooms, roomID)
		return full.Rooms.Join[roomID].Unread, window.Rooms[roomID]
	}
	both := func(want app.ConversationUnread, what string) {
		t.Helper()
		classic, sliding := counts()
		require.Equal(t, want, classic, "classic: "+what)
		require.Equal(t, want, sliding, "sliding: "+what)
	}
	unmuted := app.ConversationUnread{Notifications: 1, Highlights: 1}
	both(unmuted, "an unmuted room counts its mention")

	rule := "/v3/pushrules/global/override/" + url.PathEscape(roomID)
	muteRule := fmt.Sprintf(`{"actions":["dont_notify"],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID)
	request(http.MethodPut, rule, muteRule)
	both(app.ConversationUnread{}, "the mute zeroes both counts")
	request(http.MethodDelete, rule, "")
	both(unmuted, "unmuting restores the counts")

	// Syncs already holding the room hear of a mute set through the room override push rule. Classic sends the room's
	// zero at once. Sliding sends the mute at once as its push rule, never as the internal tag (#453); the room's zero
	// comes with its next update, as a sliding connection keeps no counts to compare.
	var position struct {
		NextBatch string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/sync", ""), &position))
	const slidingPath = "/unstable/org.matrix.simplified_msc3575/sync"
	live := fmt.Sprintf(`{"conn_id":"muted-live","room_subscriptions":{%q:{"timeline_limit":1}},"extensions":{"account_data":{"enabled":true}}}`, roomID)
	var connection struct {
		Pos string `json:"pos"`
	}
	require.NoError(t, json.Unmarshal(request(http.MethodPost, slidingPath, live), &connection))
	request(http.MethodPut, rule, muteRule)
	var next struct {
		Rooms struct {
			Join map[string]struct {
				Unread *app.ConversationUnread `json:"unread_notifications"`
			}
		}
	}
	require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/sync?since="+url.QueryEscape(position.NextBatch), ""), &next))
	require.Contains(t, next.Rooms.Join, roomID)
	require.Equal(t, &app.ConversationUnread{}, next.Rooms.Join[roomID].Unread, "an incremental classic sync sends the zero")
	var window struct {
		Pos        string `json:"pos"`
		Rooms      map[string]*app.ConversationUnread
		Extensions struct {
			AccountData struct {
				Global []json.RawMessage
				Rooms  map[string][]json.RawMessage
			} `json:"account_data"`
		}
	}
	require.NoError(t, json.Unmarshal(request(http.MethodPost, slidingPath+"?pos="+url.QueryEscape(connection.Pos), live), &window))
	global, err := json.Marshal(window.Extensions.AccountData.Global)
	require.NoError(t, err)
	require.Contains(t, string(global), `"rule_id":"`+roomID+`"`, "sliding sends the mute at once, as its rule")
	for _, data := range window.Extensions.AccountData.Rooms[roomID] {
		require.NotContains(t, string(data), app.MatrixMutedTag, "the internal tag stays off the wire")
	}
	mention(2)
	require.NoError(t, json.Unmarshal(request(http.MethodPost, slidingPath+"?pos="+url.QueryEscape(window.Pos), live), &window))
	require.Equal(t, &app.ConversationUnread{}, window.Rooms[roomID], "the room's next sliding update counts nothing")
	both(app.ConversationUnread{}, "the room override push rule zeroes both counts")
	request(http.MethodDelete, rule, "")
	both(app.ConversationUnread{Notifications: 2, Highlights: 2}, "deleting the rule restores the counts")
}

// Element's per-room "Mentions and keywords only" is the room push rule with no notify action (#375): it is stored as the
// reader's room tag, listed back as the room rule, and counts a message only when it mentions the reader, while a ring
// still counts and a mute counts nothing. The room is a group of three, so only the message rule matches its messages
// until a member leaves.
func TestMatrixMentionsOnlyRoomRuleCountsMentionsAndRings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	sender, viewer, stranger := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, sender), app.CreateConversationInput{Invitees: []uuid.UUID{viewer, stranger}})
	require.NoError(t, err)
	foreign, err := conversations.CreateConversation(conversationCreateActor(ctx, sender), app.CreateConversationInput{Invitees: []uuid.UUID{stranger}})
	require.NoError(t, err)
	insert := func(at int64, name, payload string) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,$5::jsonb FROM attribute_type WHERE namespace='native' AND kind='message' AND name=$4`, room, at, sender, name, payload)
		require.NoError(t, err)
	}
	const refs = `"refs":{"actors":[],"subjects":[]}`
	insert(1, "text", `{"body":"plain",`+refs+`}`)
	insert(2, "text", fmt.Sprintf(`{"body":"mention",%s,"mentions":{"actors":[%q]}}`, refs, viewer))
	insert(3, "call_notify", `{"type":"org.matrix.msc4075.rtc.notification","content":{"notification_type":"ring","m.mentions":{"room":true}},`+refs+`}`)
	// A ring naming no one still counts once, as every incoming ring does (S03-REPIN-TRIAGE-RULINGS (5)).
	insert(4, "call_notify", `{"type":"org.matrix.msc4075.rtc.notification","content":{"notification_type":"ring"},`+refs+`}`)
	ids, request := matrixRulesClient(t, pool, store, viewer)
	roomID := ids.Room(room)
	both := func(want app.ConversationUnread, what string) {
		t.Helper()
		var full struct {
			Rooms struct {
				Join map[string]struct {
					Unread app.ConversationUnread `json:"unread_notifications"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/sync", "", http.StatusOK), &full))
		var window struct {
			Rooms map[string]app.ConversationUnread
		}
		body := fmt.Sprintf(`{"conn_id":"mentions","room_subscriptions":{%q:{}}}`, roomID)
		require.NoError(t, json.Unmarshal(request(http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync", body, http.StatusOK), &window))
		require.Equal(t, want, full.Rooms.Join[roomID].Unread, "classic: "+what)
		require.Equal(t, want, window.Rooms[roomID], "sliding: "+what)
	}
	roomRules := func() []json.RawMessage {
		t.Helper()
		var rules struct{ Global map[string][]json.RawMessage }
		require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/pushrules/", "", http.StatusOK), &rules))
		return rules.Global["room"]
	}
	every := app.ConversationUnread{Notifications: 4, Highlights: 1}
	both(every, "a room without a rule counts the message, the mention and both rings")
	require.Empty(t, roomRules())

	rule := "/v3/pushrules/global/room/" + url.PathEscape(roomID)
	request(http.MethodPut, rule, `{"actions":["notify",{"set_tweak":"highlight"}]}`, http.StatusMethodNotAllowed)
	request(http.MethodPut, "/v3/pushrules/global/room/"+url.PathEscape(ids.Room(foreign)), `{"actions":[]}`, http.StatusForbidden)
	both(every, "a refused rule stores nothing")
	for _, actions := range []string{`[]`, `["dont_notify"]`} {
		request(http.MethodPut, rule, `{"actions":`+actions+`}`, http.StatusOK)
		listed := roomRules()
		require.Len(t, listed, 1)
		require.JSONEq(t, fmt.Sprintf(`{"rule_id":%q,"default":false,"enabled":true,"actions":[]}`, roomID), string(listed[0]))
		both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "mentions-only counts the mention and the rings, not the plain message")
	}
	mute := "/v3/pushrules/global/override/" + url.PathEscape(roomID)
	request(http.MethodPut, mute, fmt.Sprintf(`{"actions":["dont_notify"],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID), http.StatusOK)
	both(app.ConversationUnread{}, "a mute under the room rule counts nothing")
	request(http.MethodDelete, mute, "", http.StatusOK)
	request(http.MethodDelete, rule, "", http.StatusOK)
	require.Empty(t, roomRules())
	both(every, "deleting the rule restores the counts")

	// Keywords and account toggles (#375, seed decision 2026-12-29) are standard rules on the wire and change the counts
	// the same way: a keyword rule precedes the room rule, a disabled or changed default rule stops or changes its match.
	request(http.MethodPut, rule, `{"actions":[]}`, http.StatusOK)
	tags := "/v3/user/" + url.PathEscape(ids.User(viewer)) + "/rooms/" + url.PathEscape(roomID) + "/tags"
	require.NotContains(t, string(request(http.MethodGet, tags, "", http.StatusOK)), app.MatrixMentionsOnlyTag)
	require.NotContains(t, string(request(http.MethodGet, "/v3/sync", "", http.StatusOK)), app.MatrixMentionsOnlyTag, "the room rule's tag stays internal")
	keyword := "/v3/pushrules/global/content/plain-word"
	request(http.MethodPut, "/v3/pushrules/global/content/.m.rule.mine", `{"pattern":"plain","actions":["notify"]}`, http.StatusBadRequest)
	request(http.MethodPut, keyword, `{"pattern":"plain"}`, http.StatusBadRequest)
	request(http.MethodPut, keyword, `{"pattern":"PLAIN","actions":["notify",{"set_tweak":"highlight"}]}`, http.StatusOK)
	require.JSONEq(t, `{"rule_id":"plain-word","default":false,"enabled":true,"pattern":"PLAIN","actions":["notify",{"set_tweak":"highlight"}]}`,
		string(request(http.MethodGet, keyword, "", http.StatusOK)))
	// A person keeps at most 100 keyword rules, each pattern at most 255 characters (the user's consent under S15,
	// 2026-12-30, #450): a 256-character pattern and the 101st rule are refused as too large, and a rule at the cap still
	// changes. Characters count, not bytes.
	long := "/v3/pushrules/global/content/long-word"
	require.Contains(t, string(request(http.MethodPut, long, `{"pattern":"`+strings.Repeat("é", 256)+`","actions":["notify"]}`,
		http.StatusRequestEntityTooLarge)), "M_TOO_LARGE")
	request(http.MethodPut, long, `{"pattern":"`+strings.Repeat("é", 255)+`","actions":["notify"]}`, http.StatusOK)
	// The 98 other rules are stored in one write and removed in one. As 98 requests each way, they churned the row enough
	// that PostgreSQL planned the test's later keyed reads of entity_actor_attribute as scans.
	fillers := func(rules []kind.PushRule) {
		const key = `k.id=a.attribute_type_id AND k.namespace='native' AND k.kind='actor_state' AND k.name='push_rules'
		 AND a.entity_id=$1 AND a.actor_id=$1 AND a.state_key=$1::text`
		var value []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT a.value FROM entity_actor_attribute a JOIN attribute_type k ON `+key, viewer).Scan(&value))
		var stored kind.PushSettings
		require.NoError(t, json.Unmarshal(value, &stored))
		stored.Content = append(slices.DeleteFunc(stored.Content, func(rule kind.PushRule) bool { return strings.HasPrefix(rule.ID, "filler-") }), rules...)
		value, err := json.Marshal(stored)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE entity_actor_attribute a SET value=$2::jsonb,updated_at=now() FROM attribute_type k WHERE `+key, viewer, value)
		require.NoError(t, err)
	}
	others := make([]kind.PushRule, 0, 98)
	for i := range 98 {
		others = append(others, kind.PushRule{ID: fmt.Sprintf("filler-%d", i), Enabled: true, Actions: []any{}, Pattern: "zzfiller"})
	}
	fillers(others)
	require.Contains(t, string(request(http.MethodPut, "/v3/pushrules/global/content/one-too-many", `{"pattern":"zz","actions":[]}`,
		http.StatusRequestEntityTooLarge)), "M_TOO_LARGE")
	request(http.MethodPut, long, `{"pattern":"longword","actions":["notify"]}`, http.StatusOK)
	request(http.MethodDelete, long, "", http.StatusOK)
	fillers(nil)
	var listed struct {
		Global map[string][]struct {
			RuleID string `json:"rule_id"`
		}
	}
	require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/pushrules/", "", http.StatusOK), &listed))
	require.Equal(t, "plain-word", listed.Global["content"][0].RuleID, "a keyword precedes the server content rules")
	// A new keyword rule is the most important unless before or after places it (Matrix; the cases are in
	// TestKeywordRulesKeepMatrixOrder): before puts this one ahead of plain-word.
	first := "/v3/pushrules/global/content/first?before=plain-word"
	request(http.MethodPut, first, `{"pattern":"zzfirst","actions":[]}`, http.StatusOK)
	require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/pushrules/", "", http.StatusOK), &listed))
	require.Equal(t, []string{"first", "plain-word"}, []string{listed.Global["content"][0].RuleID, listed.Global["content"][1].RuleID})
	require.Contains(t, string(request(http.MethodPut, "/v3/pushrules/global/content/stray?after=.m.rule.contains_user_name",
		`{"pattern":"zz","actions":[]}`, http.StatusBadRequest)), "M_INVALID_PARAM", "a rule goes only next to a keyword rule of the reader's")
	require.Contains(t, string(request(http.MethodPut, "/v3/pushrules/global/content/team%5Cword", `{"pattern":"zz","actions":[]}`,
		http.StatusBadRequest)), "M_INVALID_PARAM", "Matrix allows no backslash in a rule_id (CodeRabbit on #450)")
	request(http.MethodDelete, "/v3/pushrules/global/content/first", "", http.StatusOK)
	both(app.ConversationUnread{Notifications: 4, Highlights: 2}, "a keyword alerts and highlights through mentions-only")
	request(http.MethodPut, keyword+"/enabled", `{"enabled":false}`, http.StatusOK)
	both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "a disabled keyword matches nothing")
	request(http.MethodDelete, keyword, "", http.StatusOK)
	request(http.MethodDelete, keyword, "", http.StatusNotFound)
	request(http.MethodDelete, rule, "", http.StatusOK)

	toggle := func(path, body string) {
		t.Helper()
		request(http.MethodPut, "/v3/pushrules/global/"+path, body, http.StatusOK)
	}
	toggle("underride/.m.rule.message/enabled", `{"enabled":false}`)
	require.JSONEq(t, `{"enabled":false}`, string(request(http.MethodGet, "/v3/pushrules/global/underride/.m.rule.message/enabled", "", http.StatusOK)))
	both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "without the message rule a plain group message does not count")
	// Element X's per-room "All messages" under that default is a room rule that notifies (seed 2026-12-29, #450).
	loud := `["notify",{"set_tweak":"sound","value":"default"}]`
	request(http.MethodPut, rule, `{"actions":`+loud+`}`, http.StatusOK)
	allMessages := roomRules()
	require.Len(t, allMessages, 1)
	require.JSONEq(t, fmt.Sprintf(`{"rule_id":%q,"default":false,"enabled":true,"actions":%s}`, roomID, loud), string(allMessages[0]))
	require.NotContains(t, string(request(http.MethodGet, tags, "", http.StatusOK)), app.MatrixAllMessagesTag)
	both(every, "an all-messages room rule counts the plain message again")
	request(http.MethodPut, rule, `{"actions":[]}`, http.StatusOK)
	require.Len(t, roomRules(), 1)
	both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "a room has one room rule: mentions only replaces all messages")
	request(http.MethodPut, rule, `{"actions":["notify"]}`, http.StatusOK)
	both(every, "all messages replaces mentions only")
	require.JSONEq(t, fmt.Sprintf(`{"rule_id":%q,"default":false,"enabled":true,"actions":["notify"]}`, roomID), string(roomRules()[0]),
		"an all-messages rule written without the sound reads back without it")
	request(http.MethodDelete, rule, "", http.StatusOK)
	require.Empty(t, roomRules(), "deleting the room rule clears it in either form")
	both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "without its room rule the room follows the account's rules again")
	toggle("override/.m.rule.is_user_mention/actions", `{"actions":["notify"]}`)
	require.JSONEq(t, `{"actions":["notify"]}`, string(request(http.MethodGet, "/v3/pushrules/global/override/.m.rule.is_user_mention/actions", "", http.StatusOK)))
	both(app.ConversationUnread{Notifications: 3}, "a mention rule that only notifies does not highlight")
	toggle("override/.m.rule.master/enabled", `{"enabled":true}`)
	both(app.ConversationUnread{}, "the master rule silences everything")
	request(http.MethodPut, "/v3/pushrules/global/override/.m.rule.master/actions", `{"actions":"notify"}`, http.StatusBadRequest)
	request(http.MethodPut, "/v3/pushrules/global/sender/"+url.PathEscape(ids.User(sender))+"/enabled", `{"enabled":false}`, http.StatusMethodNotAllowed)
	toggle("override/.m.rule.master/enabled", `{"enabled":false}`)
	toggle("override/.m.rule.is_user_mention/actions", `{"actions":["notify",{"set_tweak":"sound","value":"default"},{"set_tweak":"highlight","value":true}]}`)
	toggle("underride/.m.rule.message/enabled", `{"enabled":true}`)
	both(every, "restored defaults count as before")

	// room_member_count counts the joined members, as Synapse does (seed 2026-12-29): once a member leaves, the two left
	// match the one-to-one rule, which still notifies with the message rule off.
	toggle("underride/.m.rule.message/enabled", `{"enabled":false}`)
	both(app.ConversationUnread{Notifications: 3, Highlights: 1}, "a group of three counts no plain message without the message rule")
	leave := &app.NativeConversationLeaveService{Repository: store}
	require.NoError(t, leave.Leave(app.WithMessageIdentity(conversationCreateActor(ctx, stranger), app.MessageIdentity{DeviceID: "leaves-device",
		Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}), room))
	both(every, "a group down to two members matches the one-to-one rule")
}

// matrixRulesClient is the reader's Matrix client over the sync and push rule routes.
func matrixRulesClient(t *testing.T, pool *pgxpool.Pool, store *Store, viewer uuid.UUID) (matrixclient.MatrixIDs, func(method, path, body string, status int) []byte) {
	t.Helper()
	ctx := t.Context()
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "mentions.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.ConversationStrictRoutes(store, nil)(r)
		routes.Sliding(r, store, nil, nil)
	})
	return ids, func(method, path, body string, status int) []byte {
		t.Helper()
		actorCtx := conversationCreateActor(ctx, viewer)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = "mentions-fixture"
		actorCtx = app.WithMessageIdentity(actorCtx, identity)
		actorCtx = matrixclient.WithSession(actorCtx, matrixclient.Session{ActorID: viewer, DeviceID: identity.DeviceID, Authority: identity.Authority})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(actorCtx, method, "/_matrix/client"+path, strings.NewReader(body)))
		require.Equal(t, status, w.Code, "%s: %s", path, w.Body)
		return w.Body.Bytes()
	}
}

// Every server default rule counts by its conditions (#375, seed 2026-12-29: "No reduced variant"): the reader's display
// name and user name and @room as legacy mentions an event's m.mentions turn off (MSC3952), a room mention only from a
// sender at the room's notification level, notices, edits, member events and reactions under their own rules, and
// every incoming ring once, whatever its mentions (S03-REPIN-TRIAGE-RULINGS (5)).
func TestMatrixUnreadCountsEveryDefaultRule(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	admin, viewer, member := creationTestActors(t, pool)
	ids, request := matrixRulesClient(t, pool, store, viewer)
	// A display name is text: the "?" ending this one is a question mark, not any character.
	var name string
	require.NoError(t, pool.QueryRow(ctx, `UPDATE profile SET display_name=display_name||'?' WHERE entity_id=$1 RETURNING display_name`, viewer).Scan(&name))
	require.Greater(t, len(name), 1)
	conversations := app.ConversationService{Rooms: store}
	const refs = `"refs":{"actors":[],"subjects":[]}`
	// room is a group the admin created with the viewer and the member, holding the events, oldest first: kind, sender
	// and payload, an edit or a reaction relating to the event before it.
	room := func(events ...[3]string) uuid.UUID {
		t.Helper()
		id, err := conversations.CreateConversation(conversationCreateActor(ctx, admin), app.CreateConversationInput{Invitees: []uuid.UUID{viewer, member}})
		require.NoError(t, err)
		var previous *uuid.UUID
		for at, event := range events {
			sender := map[string]uuid.UUID{"admin": admin, "member": member}[event[1]]
			var related *uuid.UUID
			var relation *string
			if event[0] == "replace" || event[0] == "reaction" {
				related, relation = previous, &event[0]
			}
			var inserted uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,relation_id,relation_kind,state_key)
 SELECT $1,$2,id,$3::uuid,$5::jsonb,$6,$7,CASE WHEN $4='member' THEN $3::uuid::text END FROM attribute_type WHERE namespace='native' AND kind='message' AND name=$4
 RETURNING id`, id, at+1, sender, event[0], event[2], related, relation).Scan(&inserted))
			previous = &inserted
		}
		return id
	}
	text := func(body, more string) string { return fmt.Sprintf(`{"body":%q,%s%s}`, body, refs, more) }
	ring := func(mentions string) string {
		return `{"type":"org.matrix.msc4075.rtc.notification","content":{"notification_type":"ring","m.mentions":` + mentions + `},` + refs + `}`
	}
	viewerMention := fmt.Sprintf(`,"mentions":{"actors":[%q]}`, viewer)
	rooms := map[string]uuid.UUID{
		"display name":             room([3]string{"text", "member", text("hello "+name+"!", "")}),
		"display name, m.mentions": room([3]string{"text", "member", text("hello "+name+"!", `,"mentions":{}`)}),
		"display name as a glob":   room([3]string{"text", "member", text("hello "+strings.TrimSuffix(name, "?")+"s", "")}),
		"user name":                room([3]string{"text", "member", text("see "+viewer.String(), "")}),
		"@room, admin":             room([3]string{"text", "admin", text("@room look", "")}),
		"@room, member":            room([3]string{"text", "member", text("@room look", "")}),
		"room mention, admin":      room([3]string{"text", "admin", text("all", `,"mentions":{"room":true}`)}),
		"room mention, member":     room([3]string{"text", "member", text("all", `,"mentions":{"room":true}`)}),
		"notice":                   room([3]string{"text", "member", text("bot", `,"text_type":"notice"`)}),
		"edit mentioning":          room([3]string{"text", "member", text("first", "")}, [3]string{"replace", "member", text("* first", viewerMention)}),
		"edit":                     room([3]string{"text", "member", text("first", "")}, [3]string{"replace", "member", text("* second", `,"mentions":{}`)}),
		"reaction":                 room([3]string{"text", "member", text("first", "")}, [3]string{"reaction", "member", `{"key":"+1",` + refs + `}`}),
		"member event":             room([3]string{"member", "member", `{"membership":"leave"}`}),
		"room ring, admin":         room([3]string{"call_notify", "admin", ring(`{"room":true}`)}),
		"room ring, member":        room([3]string{"call_notify", "member", ring(`{"room":true}`)}),
		"ring naming the viewer":   room([3]string{"call_notify", "member", ring(fmt.Sprintf(`{"user_ids":[%q]}`, ids.User(viewer)))}),
		"ring naming another":      room([3]string{"call_notify", "member", ring(fmt.Sprintf(`{"user_ids":[%q]}`, ids.User(admin)))}),
		"ring without m.mentions":  room([3]string{"call_notify", "member", `{"type":"org.matrix.msc4075.rtc.notification","content":{"notification_type":"ring"},` + refs + `}`}),
		"keyword":                  room([3]string{"text", "member", text("the Plain-Words.", "")}),
		"keyword across lines":     room([3]string{"text", "member", text("the plain\nwords", "")}),
		"keyword inside a word":    room([3]string{"text", "member", text("plain-wordsé", "")}),
		"keyword by case folding":  room([3]string{"text", "member", text("the plain-wordſ", "")}),
		"silent keyword":           room([3]string{"text", "member", text("the quietword", "")}),
	}
	// Each message takes the actions of the first keyword rule that matches it, not of the first rule: a silent keyword
	// listed first silences only its own matches.
	request(http.MethodPut, "/v3/pushrules/global/content/quiet", `{"pattern":"quietword","actions":[]}`, http.StatusOK)
	// A keyword is matched as a push matches it (Core decides both): `*` stays on one line, a word boundary is a
	// character other than a letter, digit or underscore, and case folds as Go folds it (ſ is s), whatever the
	// database's locale.
	request(http.MethodPut, "/v3/pushrules/global/content/plain", `{"pattern":"plain*words","actions":["notify",{"set_tweak":"highlight"}]}`, http.StatusOK)
	check := func(want map[string]app.ConversationUnread, what string) {
		t.Helper()
		var sync struct {
			Rooms struct {
				Join map[string]struct {
					Unread app.ConversationUnread `json:"unread_notifications"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(request(http.MethodGet, "/v3/sync", "", http.StatusOK), &sync))
		got := make(map[string]app.ConversationUnread, len(rooms))
		for name, id := range rooms {
			got[name] = sync.Rooms.Join[ids.Room(id)].Unread
		}
		require.Equal(t, want, got, what)
	}
	notify, highlight := app.ConversationUnread{Notifications: 1}, app.ConversationUnread{Notifications: 1, Highlights: 1}
	want := map[string]app.ConversationUnread{
		"display name": highlight, "display name, m.mentions": notify, "display name as a glob": notify, "user name": highlight,
		"@room, admin": highlight, "@room, member": notify, "room mention, admin": highlight, "room mention, member": notify,
		"notice": {}, "edit mentioning": {Notifications: 2, Highlights: 1}, "edit": notify, "reaction": notify, "member event": {},
		"room ring, admin": notify, "room ring, member": notify, "ring naming the viewer": notify, "ring naming another": notify,
		"ring without m.mentions": notify,
		"keyword":                 highlight, "keyword across lines": notify, "keyword inside a word": notify, "keyword by case folding": highlight, "silent keyword": {},
	}
	check(want, "the default rules")
	for path, actions := range map[string]string{
		"override/.m.rule.suppress_notices/enabled":      `{"enabled":false}`,
		"override/.m.rule.suppress_edits/enabled":        `{"enabled":false}`,
		"override/.m.rule.reaction/actions":              `{"actions":["notify"]}`,
		"override/.m.rule.member_event/actions":          `{"actions":["notify"]}`,
		"override/.m.rule.contains_display_name/enabled": `{"enabled":false}`,
	} {
		request(http.MethodPut, "/v3/pushrules/global/"+path, actions, http.StatusOK)
	}
	want["notice"], want["edit"], want["reaction"], want["member event"] = notify, app.ConversationUnread{Notifications: 2}, app.ConversationUnread{Notifications: 2}, notify
	want["display name"] = notify
	check(want, "changed rules: notices, edits, reactions and member events notify; the display name only notifies")
}
