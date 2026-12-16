package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixReadMarkersPersistAtomicallyThroughHTTP(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	createRoom := func(peer uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, author), app.CreateConversationInput{
			Direct: true, Invitees: []uuid.UUID{peer},
		})
		require.NoError(t, err)
		return room
	}
	room, otherRoom := createRoom(viewer), createRoom(outsider)
	appendText := func(room uuid.UUID, timestamp int64, root *uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,payload)
 SELECT $1,$2,id,$3,$4,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, timestamp, author, root).Scan(&id))
		return id
	}
	older := appendText(room, 1, nil)
	root := appendText(room, 2, nil)
	threadReply := appendText(room, 3, &root)
	foreign := appendText(otherRoom, 1, nil)

	controls, kinds, err := store.MatrixReadMarks(conversationCreateActor(ctx, author))
	require.NoError(t, err)
	ids := matrixclient.MatrixIDs{Server: "test.invalid"}
	handler := &matrixclient.StateHandler{Messages: &app.NativeMessageService{Controls: controls}, ReceiptKinds: kinds,
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Logger: zap.NewNop()}
	router := chi.NewRouter()
	matrixclient.Mount(router, matrixclient.RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes: func(r chi.Router) {
			handler.ReadMarkerRoutes(r)
			routes.RoomReadMarkerRoutes(store)(r)
		},
	})
	request := func(actor uuid.UUID, method, path, body string) *httptest.ResponseRecorder {
		const device = "fixture-device"
		requestCtx := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
		identity := app.MessageIdentity{DeviceID: device, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
		requestCtx = app.WithMessageIdentity(requestCtx, identity)
		requestCtx = matrixclient.WithSession(requestCtx, matrixclient.Session{ActorID: actor, DeviceID: device, Authority: identity.Authority})
		req := httptest.NewRequestWithContext(requestCtx, method, "/_matrix/client/v3"+path, strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	post := func(actor uuid.UUID, path, body string) *httptest.ResponseRecorder {
		return request(actor, http.MethodPost, "/rooms/"+url.PathEscape(ids.Room(room))+path, body)
	}
	marker := func(actor uuid.UUID, fully, public, private uuid.UUID, status int) {
		t.Helper()
		body := fmt.Sprintf(`{"m.fully_read":%q,"m.read":%q,"m.read.private":%q}`,
			matrixclient.Event(fully), matrixclient.Event(public), matrixclient.Event(private))
		result := post(actor, "/read_markers", body)
		require.Equal(t, status, result.Code, result.Body.String())
	}
	marker(outsider, root, root, root, http.StatusForbidden)
	marker(viewer, root, foreign, root, http.StatusBadRequest)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND relation_kind IN ('fully_read','receipt')`, room).Scan(&count))
	require.Zero(t, count, "invalid later marker rolls back an earlier valid mark")

	marker(viewer, root, root, root, http.StatusOK)
	marker(viewer, root, root, root, http.StatusOK)
	marker(viewer, older, older, older, http.StatusOK)
	var since string
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&since))
	receipt := func(wire string, target uuid.UUID) string {
		return "/receipt/" + wire + "/" + url.PathEscape(matrixclient.Event(target))
	}
	w := post(viewer, receipt("m.read", threadReply), `{"thread_id":"main"}`)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	w = post(viewer, receipt("m.read.private", threadReply), fmt.Sprintf(`{"thread_id":%q}`, matrixclient.Event(older)))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	w = post(viewer, receipt("m.read.private", threadReply), fmt.Sprintf(`{"thread_id":%q}`, matrixclient.Event(root)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var responses [2]*httptest.ResponseRecorder
	var workers sync.WaitGroup
	for i := range responses {
		workers.Go(func() { responses[i] = post(viewer, receipt("m.read", root), `{"thread_id":"main"}`) })
	}
	workers.Wait()
	for _, response := range responses {
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}

	type mark struct {
		Key, Relation  string
		Sender, Target uuid.UUID
		Owner, Root    *uuid.UUID
	}
	rows, err := pool.Query(ctx, `SELECT state_key, relation_kind, sender_id, relation_id, owner_actor_id, reply_root_id FROM message
 WHERE scope_id=$1 AND relation_kind IN ('fully_read','receipt')`, room)
	require.NoError(t, err)
	actual, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mark])
	require.NoError(t, err)
	require.ElementsMatch(t, []mark{
		{Key: "m.fully_read", Relation: "fully_read", Sender: viewer, Target: root, Owner: &viewer},
		{Key: viewer.String() + "|m.read|unthreaded", Relation: "receipt", Sender: viewer, Target: root},
		{Key: viewer.String() + "|m.read|main", Relation: "receipt", Sender: viewer, Target: root},
		{Key: "m.read.private|unthreaded", Relation: "receipt", Sender: viewer, Target: root, Owner: &viewer},
		{Key: "m.read.private|root:" + root.String(), Relation: "receipt", Sender: viewer, Target: threadReply, Owner: &viewer, Root: &root},
	}, actual)

	viewerCtx := conversationCreateActor(ctx, viewer)
	current, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, current[room], 5)
	page, err := store.ReadConversationSync(viewerCtx, app.ConversationSyncRead{Room: &room, Markers: true})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1)
	require.ElementsMatch(t, current[room], page.Rooms[0].Markers)
	delta, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, &since, false)
	require.NoError(t, err)
	require.Len(t, delta[room], 2)
	require.ElementsMatch(t, []string{"m.read", "m.read.private"}, []string{delta[room][0].WireType, delta[room][1].WireType})
	fullyRead, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, true)
	require.NoError(t, err)
	require.Len(t, fullyRead[room], 1)
	require.Equal(t, "account_data", fullyRead[room][0].Channel)
	require.Equal(t, "m.fully_read", fullyRead[room][0].WireType)
	require.Equal(t, &root, fullyRead[room][0].RelationID)

	authorMarks, err := store.ReadMatrixRoomMarkers(conversationCreateActor(ctx, author), []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, authorMarks[room], 2, "a reader sees the other user's public receipts only")
	for _, rec := range authorMarks[room] {
		require.Equal(t, "m.read", rec.WireType)
		require.Nil(t, rec.OwnerActorID)
	}
	outsiderMarks, err := store.ReadMatrixRoomMarkers(conversationCreateActor(ctx, outsider), []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Empty(t, outsiderMarks, "an unreadable room yields no marker")

	markerURL := func(owner uuid.UUID) string {
		return "/user/" + url.PathEscape(ids.User(owner)) + "/rooms/" + url.PathEscape(ids.Room(room)) + "/account_data/m.fully_read"
	}
	response := request(viewer, http.MethodGet, markerURL(viewer), "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.JSONEq(t, fmt.Sprintf(`{"event_id":%q}`, matrixclient.Event(root)), response.Body.String())
	require.Equal(t, http.StatusNotFound, request(author, http.MethodGet, markerURL(author), "").Code, "room peers cannot infer the private marker")
	require.Equal(t, http.StatusNotFound, request(outsider, http.MethodGet, markerURL(outsider), "").Code, "unreadable and unset markers give the same response")
	require.Equal(t, http.StatusForbidden, request(author, http.MethodGet, markerURL(viewer), "").Code)
}

func TestMatrixFullyReadReceiptSyncsAsReadMarkersDo(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	appendText := func(timestamp int64) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, timestamp, author).Scan(&id))
		return id
	}
	first, second := appendText(1), appendText(2)

	controls, kinds, err := store.MatrixReadMarks(conversationCreateActor(ctx, author))
	require.NoError(t, err)
	ids := matrixclient.MatrixIDs{Server: "test.invalid"}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	handler := &matrixclient.StateHandler{Messages: &app.NativeMessageService{Controls: controls}, ReceiptKinds: kinds,
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
	sync := &matrixclient.SyncRoutes{Tokens: tokens, Logger: zap.NewNop(), Envelopes: matrixclient.Envelopes{IDs: ids}}
	router := chi.NewRouter()
	matrixclient.Mount(router, matrixclient.RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes: func(r chi.Router) {
			handler.ReadMarkerRoutes(r)
			sync.ConversationStrictRoutes(store, nil)(r)
		},
	})
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		const device = "fixture-device"
		requestCtx := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
		identity := app.MessageIdentity{DeviceID: device, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
		requestCtx = app.WithMessageIdentity(requestCtx, identity)
		requestCtx = matrixclient.WithSession(requestCtx, matrixclient.Session{ActorID: viewer, DeviceID: device, Authority: identity.Authority})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(requestCtx, method, "/_matrix/client/v3"+path, strings.NewReader(body)))
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.Bytes()
	}
	roomPath := "/rooms/" + url.PathEscape(ids.Room(room))
	next := ""
	// pull is the next sync's m.fully_read account data event for the room.
	pull := func() string {
		t.Helper()
		path := "/sync"
		if next != "" {
			path += "?since=" + url.QueryEscape(next)
		}
		var body struct {
			Next  string `json:"next_batch"`
			Rooms struct {
				Join map[string]struct {
					AccountData struct{ Events []json.RawMessage } `json:"account_data"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(request(http.MethodGet, path, "", http.StatusOK), &body))
		next = body.Next
		for _, event := range body.Rooms.Join[ids.Room(room)].AccountData.Events {
			if strings.Contains(string(event), `"m.fully_read"`) {
				return string(event)
			}
		}
		return ""
	}
	stored := func() string {
		t.Helper()
		var row string
		require.NoError(t, pool.QueryRow(ctx, `SELECT jsonb_build_array(state_key, relation_kind, sender_id, owner_actor_id,
 reply_root_id, payload)::text FROM message WHERE scope_id=$1 AND relation_kind='fully_read'`, room).Scan(&row))
		return row
	}
	marker := func(target uuid.UUID) string {
		return fmt.Sprintf(`{"type":"m.fully_read","content":{"event_id":%q}}`, matrixclient.Event(target))
	}

	request(http.MethodPost, roomPath+"/read_markers", fmt.Sprintf(`{"m.fully_read":%q}`, matrixclient.Event(first)), http.StatusOK)
	require.JSONEq(t, marker(first), pull())
	viaReadMarkers := stored()

	receipt := roomPath + "/receipt/m.fully_read/" + url.PathEscape(matrixclient.Event(second))
	request(http.MethodPost, receipt, `{"thread_id":"main"}`, http.StatusBadRequest)
	require.Empty(t, pull(), "a refused receipt changes nothing")
	request(http.MethodPost, receipt, `{}`, http.StatusOK)
	require.JSONEq(t, marker(second), pull(), "the next sync carries the marker the receipt set")
	require.Equal(t, viaReadMarkers, stored(), "the receipt stores the row read_markers stores")
}
