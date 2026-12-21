package postgres

import (
	"context"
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
	t.Run("sliding main count", func(t *testing.T) {
		rooms := []app.ConversationSyncRoom{{ID: room}}
		require.NoError(t, store.WithReadTransaction(conversationCreateActor(ctx, viewer), func(ctx context.Context, bound *BoundStore) error {
			return readConversationUnread(ctx, bound, rooms, false, false)
		}))
		require.Equal(t, &threaded.Total, rooms[0].Unread)
		require.Empty(t, rooms[0].UnreadThreads)
	})
	for _, bad := range []string{`"true"`, `null`} {
		filter := `{"room":{"timeline":{"unread_thread_notifications":` + bad + `}}}`
		out := request(viewer, http.MethodGet, "/sync?filter="+url.QueryEscape(filter), "", http.StatusBadRequest)
		require.Contains(t, out.Body.String(), "M_BAD_JSON")
	}
}
