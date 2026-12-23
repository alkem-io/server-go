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

// With a position, a marker read visits only the keys with a row the position does not show, and of each such key
// only the rows from the target time of its newest row on: long marker histories stay unread. A key's current marker
// is still the one on its newest target, also when a concurrent write left a newer row on an older target, and a fresh
// room still reads every key.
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
	// Other rooms hold most messages, as in production: one room's rows are a small share of the table, so the
	// planner reads them through the room's indexes.
	_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,n,t.id,$2,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM generate_series(1,30000) n CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'`,
		other, author)
	require.NoError(t, err)
	const history = 300
	rows, err := pool.Query(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,n*10,t.id,$2,'{"body":"message","refs":{"actors":[],"subjects":[]}}'
 FROM generate_series(1,$3::int) n CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'
 RETURNING origin_server_ts,id`, room, author, history+2)
	require.NoError(t, err)
	type text struct {
		At int64
		ID uuid.UUID
	}
	inserted, err := pgx.CollectRows(rows, pgx.RowToStructByPos[text])
	require.NoError(t, err)
	texts := make([]uuid.UUID, history+3) // text i is stamped 10*i: a room's rows have distinct times
	for _, row := range inserted {
		texts[row.At/10] = row.ID
	}
	// mark stores one row per target, each offset after its target's time as the write path stamps it, and returns
	// the newest. Each key's history takes its own offset below 10, so it interleaves with the texts.
	mark := func(name string, sender uuid.UUID, owner *uuid.UUID, key string, offset int64, targets ...int64) uuid.UUID {
		t.Helper()
		ids := make([]uuid.UUID, len(targets))
		for i, at := range targets {
			ids[i] = texts[at]
		}
		relation := "receipt"
		if name == "fully_read" {
			relation = name
		}
		var newest uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `WITH added AS (
 INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,payload)
 SELECT target.scope_id,target.origin_server_ts+$1,t.id,$2,$3,$4,target.id,$5,'{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}'
 FROM message target CROSS JOIN attribute_type t
 WHERE target.id=ANY($6::uuid[]) AND t.namespace='native' AND t.kind='message' AND t.name=$7
 RETURNING id,origin_server_ts
) SELECT id FROM added ORDER BY origin_server_ts DESC LIMIT 1`, offset, sender, owner, key, relation, ids, name).Scan(&newest))
		return newest
	}
	all := make([]int64, history)
	for i := range all {
		all[i] = int64(i + 1)
	}
	authorRead := mark("receipt", author, nil, author.String()+"|m.read|unthreaded", 1, all...)
	fullyRead := mark("fully_read", viewer, &viewer, "m.fully_read", 2, all...)
	mark("private_receipt", viewer, &viewer, "m.read.private|unthreaded", 3, all...)
	privateRead := mark("private_receipt", viewer, &viewer, "m.read.private|unthreaded", 1000, history+2)
	publicKey := viewer.String() + "|m.read|unthreaded"
	mark("receipt", viewer, nil, publicKey, 4, all...)
	var since string
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&since))
	publicRead := mark("receipt", viewer, nil, publicKey, 2000, history+2)
	mark("private_receipt", viewer, &viewer, "m.read.private|unthreaded", 2000, history+1) // newer row, older target
	_, err = pool.Exec(ctx, `ANALYZE message`)
	require.NoError(t, err)

	viewerCtx := conversationCreateActor(ctx, viewer)
	delta, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, &since, false)
	require.NoError(t, err)
	require.Len(t, delta[room], 1, "only the moved public receipt is new; the private one still points at its newest target")
	require.Equal(t, publicRead, delta[room][0].ID)
	require.Equal(t, "m.read", delta[room][0].WireType)
	require.Equal(t, &texts[history+2], delta[room][0].RelationID)

	full, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	current := map[uuid.UUID]uuid.UUID{}
	for _, rec := range full[room] {
		current[rec.ID] = *rec.RelationID
	}
	require.Equal(t, map[uuid.UUID]uuid.UUID{authorRead: texts[history], fullyRead: texts[history],
		privateRead: texts[history+2], publicRead: texts[history+2]}, current)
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
	// kindReads counts the scans of attribute_type: the marker kinds are read once, not once per marker row.
	var kindReads func(planNode) float64
	kindReads = func(n planNode) float64 {
		var reads float64
		if n.Relation == "attribute_type" {
			reads = n.loops()
		}
		for _, kid := range n.Children {
			reads += kindReads(kid)
		}
		return reads
	}
	everything, err := sqlc.New(probe).ReadMatrixRoomMarkers(ctx, sqlc.ReadMatrixRoomMarkersParams{Rooms: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, everything, 4)
	t.Logf("full read plan:%s", tree(probe.plan))
	require.Equal(t, float64(1), kindReads(probe.plan), "the full read looks the marker kinds up once")
	explained, err := sqlc.New(probe).ReadMatrixRoomMarkersSince(ctx, sqlc.ReadMatrixRoomMarkersSinceParams{
		Rooms: []uuid.UUID{room}, SinceSnapshot: since,
	})
	require.NoError(t, err)
	require.Len(t, explained, 1)
	t.Logf("since read plan:%s", tree(probe.plan))
	require.Equal(t, float64(1), kindReads(probe.plan), "the since read looks the marker kinds up once")
	var reads float64
	var visit func(planNode)
	visit = func(n planNode) {
		if n.Relation == "message" {
			// A row a scan rejects was still read. The changed-key scan is the exception: its range starts at the
			// position's xmin, which any concurrent transaction in the cluster can hold back, so the rows it rejects
			// as already visible depend on other sessions, not on this statement. A bitmap scan names its index below.
			index := n.Index
			for _, kid := range n.Children {
				if kid.Kind == "Bitmap Index Scan" {
					index = kid.Index
				}
			}
			read := n.Rows
			if index != "idx_message_scope_tx" {
				read += n.Discarded + n.Rechecked
			}
			reads += read * n.loops()
		}
		for _, kid := range n.Children {
			visit(kid)
		}
	}
	visit(probe.plan)
	require.Less(t, reads, float64(40), "the four keys' %d-row histories stay unread", 4*history)
}
