package postgres

import (
	"context"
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
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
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
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM read_marker WHERE room_id=$1`, room).Scan(&count))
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
		Reader         uuid.UUID
		Kind, Category string
		Target         uuid.UUID
	}
	rows, err := pool.Query(ctx, `SELECT reader_id, kind, category, target_id FROM read_marker WHERE room_id=$1`, room)
	require.NoError(t, err)
	actual, err := pgx.CollectRows(rows, pgx.RowToStructByPos[mark])
	require.NoError(t, err)
	require.ElementsMatch(t, []mark{
		{Reader: viewer, Kind: "fully_read", Category: "unthreaded", Target: root},
		{Reader: viewer, Kind: "receipt", Category: "unthreaded", Target: root},
		{Reader: viewer, Kind: "receipt", Category: "main", Target: root},
		{Reader: viewer, Kind: "private_receipt", Category: "unthreaded", Target: root},
		{Reader: viewer, Kind: "private_receipt", Category: "root:" + root.String(), Target: threadReply},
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
		require.NoError(t, pool.QueryRow(ctx, `SELECT jsonb_build_array(count(*), max(reader_id::text), max(category))::text
 FROM read_marker WHERE room_id=$1 AND kind='fully_read'`, room).Scan(&row))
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

// With a position, a marker read visits only the markers moved after it, and without one each key's single row: a read
// costs what moved, or the room's keys, never a marker history. Neither read touches message or the kind declarations.
func TestMatrixRoomMarkersReadOnlyChangedKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	create := func(peer uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
			app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
		require.NoError(t, err)
		return room
	}
	room, other := create(viewer), create(outsider)
	// Other rooms hold most markers, as in production: one room's keys are a small share of the table, so the planner
	// reads them through the room's indexes.
	_, err := pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT $1,gen_random_uuid(),'receipt','unthreaded',gen_random_uuid(),n FROM generate_series(1,30000) n`, other)
	require.NoError(t, err)
	const members, texts = 300, 302
	rows, err := pool.Query(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,n*10,t.id,$2,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM generate_series(1,$3::int) n CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'
 RETURNING origin_server_ts,id`, room, author, texts)
	require.NoError(t, err)
	type text struct {
		At int64
		ID uuid.UUID
	}
	inserted, err := pgx.CollectRows(rows, pgx.RowToStructByPos[text])
	require.NoError(t, err)
	ids := make([]uuid.UUID, texts+1) // text i is stamped 10*i
	for _, row := range inserted {
		ids[row.At/10] = row.ID
	}
	// A busy room: every other member's public receipt is a key of its own.
	_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT $1,gen_random_uuid(),'receipt','unthreaded',target.id,target.origin_server_ts
 FROM generate_series(1,$2::int) n JOIN message target ON target.scope_id=$1 AND target.origin_server_ts=10*n`, room, members)
	require.NoError(t, err)
	controls, kinds, err := store.MatrixReadMarks(conversationCreateActor(ctx, viewer))
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}
	write := func(actor uuid.UUID, wire string, target int) {
		t.Helper()
		payload := `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`
		if wire == "m.fully_read" {
			payload = `{"refs":{"actors":[],"subjects":[]}}`
		}
		results, err := service.QueueState(conversationCreateActor(ctx, actor), []app.MessageWrite{{ScopeID: room,
			KindID: kinds[wire], RelationID: &ids[target], Payload: json.RawMessage(payload)}})
		require.NoError(t, err)
		require.Equal(t, app.MessageInserted, results[0].Outcome)
	}
	// The reader's markers move forward five times each; a key still has one row.
	for target := 296; target <= 300; target++ {
		write(viewer, "m.read", target)
		write(viewer, "m.read.private", target)
		write(viewer, "m.fully_read", target)
	}
	write(author, "m.read", 300)
	var since string
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&since))
	write(viewer, "m.read", texts)
	var markers int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM read_marker WHERE room_id=$1`, room).Scan(&markers))
	require.Equal(t, members+4, markers, "one row per key")
	_, err = pool.Exec(ctx, `ANALYZE read_marker`)
	require.NoError(t, err)

	viewerCtx := conversationCreateActor(ctx, viewer)
	delta, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, &since, false)
	require.NoError(t, err)
	require.Len(t, delta[room], 1, "only the moved public receipt is new")
	require.Equal(t, viewer, *delta[room][0].SenderID)
	require.Equal(t, "m.read", delta[room][0].WireType)
	require.Equal(t, &ids[texts], delta[room][0].RelationID)

	full, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Len(t, full[room], members+4)
	type key struct {
		Kind   string
		Reader uuid.UUID
	}
	current := map[key]uuid.UUID{}
	for _, rec := range full[room] {
		current[key{rec.Kind, *rec.SenderID}] = *rec.RelationID
	}
	require.Equal(t, ids[texts], current[key{"receipt", viewer}])
	require.Equal(t, ids[300], current[key{"private_receipt", viewer}])
	require.Equal(t, ids[300], current[key{"fully_read", viewer}])
	require.Equal(t, ids[300], current[key{"receipt", author}])
	fresh, err := readValue(viewerCtx, store, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SyncStateRecord, error) {
		return bound.readMatrixRoomMarkers(ctx, []uuid.UUID{room}, &since, []uuid.UUID{room}, false, false)
	})
	require.NoError(t, err)
	require.Equal(t, full, fresh, "a room fresh to the client reads every key")

	tx := activityViewerTx(t, pool, viewer, "force_custom_plan")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	probe := &cardMessagePlan{Tx: tx}
	// tree prints a plan's nodes; a failing run shows what each read did.
	tree := func(plan planNode) string {
		var out strings.Builder
		var walk func(planNode, int)
		walk = func(n planNode, depth int) {
			fmt.Fprintf(&out, "\n%s%s %s %s %s%s cond=%q filter=%q rows=%.0f loops=%.0f removed=%.0f",
				strings.Repeat("  ", depth), n.Relationship, n.Kind, n.Relation+n.CTE, n.Index, n.Subplan, n.IndexCond, n.Filter,
				n.Rows, n.loops(), n.Discarded)
			for _, kid := range n.Children {
				walk(kid, depth+1)
			}
		}
		walk(plan, 0)
		return out.String()
	}
	// reads counts the read_marker rows a plan read, the rows its scans rejected included. The changed-row scan is the
	// exception for rejected rows: its range starts at the position's xmin, which any concurrent transaction in the
	// cluster can hold back, so the rows it rejects as already visible depend on other sessions, not on this statement.
	// A bitmap scan names its index below. others counts the scans of message and attribute_type.
	measure := func(plan planNode) (reads, others float64) {
		var visit func(planNode)
		visit = func(n planNode) {
			switch n.Relation {
			case "read_marker":
				index := n.Index
				for _, kid := range n.Children {
					if kid.Kind == "Bitmap Index Scan" {
						index = kid.Index
					}
				}
				read := n.Rows
				if index != "idx_read_marker_room_tx" {
					read += n.Discarded + n.Rechecked
				}
				reads += read * n.loops()
			case "message", "attribute_type":
				others += n.loops()
			}
			for _, kid := range n.Children {
				visit(kid)
			}
		}
		visit(plan)
		return reads, others
	}
	everything, err := sqlc.New(probe).ReadMatrixRoomMarkers(ctx, sqlc.ReadMatrixRoomMarkersParams{Rooms: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, everything, members+4)
	t.Logf("full read plan:%s", tree(probe.plan))
	reads, others := measure(probe.plan)
	require.Zero(t, others, "the full read reads neither message nor the kind declarations")
	require.LessOrEqual(t, reads, float64(members+4), "the full read reads each key's one row")
	explained, err := sqlc.New(probe).ReadMatrixRoomMarkersSince(ctx, sqlc.ReadMatrixRoomMarkersSinceParams{
		Rooms: []uuid.UUID{room}, SinceSnapshot: since,
	})
	require.NoError(t, err)
	require.Len(t, explained, 1)
	t.Logf("since read plan:%s", tree(probe.plan))
	reads, others = measure(probe.plan)
	require.Zero(t, others, "the since read reads neither message nor the kind declarations")
	require.Less(t, reads, float64(10), "the since read reads the moved marker, not the room's %d keys", members+4)

	// The account-data read asks for the reader's fully_read alone: its one key, in the generic plan a cached statement
	// runs as well, not the room's markers.
	only, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, true)
	require.NoError(t, err)
	require.Len(t, only[room], 1)
	require.Equal(t, "fully_read", only[room][0].Kind)
	require.Equal(t, &ids[300], only[room][0].RelationID)
	generic, err := explainGeneric(ctx, tx.Conn(), sqlc.ReadMatrixRoomMarkers)
	require.NoError(t, err)
	own := generic.matchingScans(scanIdentity{"public", "read_marker", "own"})
	require.Len(t, own, 1, tree(generic))
	require.Equal(t, "read_marker_pkey", own[0].Index, tree(generic))
	for _, column := range []string{"room_id", "reader_id", "kind", "category"} {
		require.Contains(t, own[0].IndexCond, column, "the fully_read-only read looks its key up:%s", tree(generic))
	}
}
