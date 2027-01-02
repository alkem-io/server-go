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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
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
	trace.names = nil
	mark(viewer, "m.read.private", thread, threadBody)
	// A thread receipt is one marker statement, placement included, beside the session's identity and the D1 outbox row.
	require.Equal(t, []string{"raw SQL", "SetMessageIdentity", "NativeMessageIdentityMatches", "WriteMatrixReadMarker",
		"StampOutboxAuthoring", "InsertOutbox"}, trace.names, "no placement or ancestor read of its own")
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
		require.Zero(t, countReadQuery(trace.names, "PushRuleReaders"), "the count uses the rooms and tags the sync read, no reader read")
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

// A muted room counts nothing in either sync, as a Matrix server counts a room under a dont_notify override rule: the
// standard room override push rule, the room's only mute on the wire (#453).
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

	// Syncs already holding the room hear of a mute set through the room override push rule. Classic sends the room's
	// zero at once. Sliding sends the mute at once as the rule in m.push_rules; the room's zero comes with its next
	// update, as a sliding connection keeps no counts to compare.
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
	rule := "/v3/pushrules/global/override/" + url.PathEscape(roomID)
	request(http.MethodPut, rule, fmt.Sprintf(`{"actions":["dont_notify"],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID))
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
	require.Len(t, window.Extensions.AccountData.Global, 1)
	require.Contains(t, string(window.Extensions.AccountData.Global[0]), fmt.Sprintf(`"rule_id":%q`, roomID),
		"sliding sends the mute at once, as the room's override rule")
	require.Len(t, window.Extensions.AccountData.Rooms[roomID], 1)
	require.NotContains(t, string(window.Extensions.AccountData.Rooms[roomID][0]), app.MatrixMutedTag, "and never the internal tag (#453)")
	mention(2)
	require.NoError(t, json.Unmarshal(request(http.MethodPost, slidingPath+"?pos="+url.QueryEscape(window.Pos), live), &window))
	require.Equal(t, &app.ConversationUnread{}, window.Rooms[roomID], "the room's next sliding update counts nothing")
	// A changed config reads the room again apart from its kept state; it keeps the room's mute with its tags.
	var reread struct {
		Pos   string `json:"pos"`
		Rooms map[string]*app.ConversationUnread
	}
	reconfigured := strings.Replace(live, `"timeline_limit":1`, `"timeline_limit":2`, 1)
	require.NoError(t, json.Unmarshal(request(http.MethodPost, slidingPath+"?pos="+url.QueryEscape(window.Pos), reconfigured), &reread))
	require.Contains(t, reread.Rooms, roomID)
	require.Equal(t, &app.ConversationUnread{}, reread.Rooms[roomID], "a room read again for a changed config stays muted")
	both(app.ConversationUnread{}, "the room override push rule zeroes both counts")
	request(http.MethodDelete, rule, "")
	both(app.ConversationUnread{Notifications: 2, Highlights: 2}, "deleting the rule restores the counts")
	// Both count under the account rules, read with the rooms' tags: sliding without the account_data extension too.
	request(http.MethodPut, "/v3/pushrules/global/override/.m.rule.is_user_mention/actions", `{"actions":[]}`)
	both(app.ConversationUnread{}, "a silent mention rule counts nothing")
}
