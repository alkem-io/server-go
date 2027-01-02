package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
)

// Each write that changes what a sync shows of a direct or group room without a message row marks the room in its own
// transaction, so a continuing sync reads it again (#325): an actor's new or removed avatar, the deletion of its avatar
// file by its owner or a trusted caller (#481), its parking and a guest's upgrade mark the rooms where the actor holds a
// role. A room the write does not concern keeps its mark.
func TestRoomChangeMarks(t *testing.T) {
	p := newProducerFixture(t)
	ctx := t.Context()
	peer, _ := convOtherActor(t, p.pool, "mark-peer", "Mark Peer")
	other, _ := convOtherActor(t, p.pool, "mark-other", "Mark Other")
	unrelated := convRoom(t, p.pool, peer, other, false)
	mark := func(room uuid.UUID) *string {
		var tx *string
		require.NoError(t, p.pool.QueryRow(ctx, `SELECT change_tx::text FROM room WHERE id=$1`, room).Scan(&tx))
		return tx
	}
	marks := func(t *testing.T, room uuid.UUID, write func()) {
		t.Helper()
		before, untouched := mark(room), mark(unrelated)
		write()
		require.NotNil(t, mark(room))
		require.NotEqual(t, before, mark(room), "the write marks the room where the actor holds a role")
		require.Equal(t, untouched, mark(unrelated), "a room without the actor keeps its mark")
	}

	actor, _ := convOtherActor(t, p.pool, "mark-actor", "Mark Actor")
	room := convRoom(t, p.pool, actor, peer, false)
	var bucket uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, actor).Scan(&bucket))
	avatar := p.upload(t, bucket, actor, "image/png", 400, 400)
	attachments := &app.FileAttachService{Repository: p.store}
	var attached uuid.UUID
	marks(t, room, func() {
		var err error
		attached, err = attachments.Attach(p.as(actor), app.FileAttachment{Owner: actor, File: avatar, Destination: "avatar"})
		require.NoError(t, err)
	})
	marks(t, room, func() { require.NoError(t, attachments.Detach(p.as(actor), actor, attached, "avatar")) })
	deletes := &app.FileDeleteService{Repository: p.store}
	for _, remove := range []func(file uuid.UUID) error{
		func(file uuid.UUID) error { _, err := deletes.Delete(p.as(actor), file); return err },
		func(file uuid.UUID) error { _, err := deletes.DeleteForTrustedCaller(ctx, file, nil); return err },
	} {
		file := p.upload(t, bucket, actor, "image/png", 400, 400)
		_, err := attachments.Attach(p.as(actor), app.FileAttachment{Owner: actor, File: file, Destination: "avatar"})
		require.NoError(t, err)
		marks(t, room, func() { require.NoError(t, remove(file)) })
		var left int64
		require.NoError(t, p.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM profile WHERE entity_id=$1 AND avatar_file_id IS NOT NULL)
 + (SELECT count(*) FROM link WHERE owner_entity_id=$1 AND role=link_protocol_role('mxc_avatar')) + (SELECT count(*) FROM file WHERE id=$2)`,
			actor, file).Scan(&left))
		require.Zero(t, left, "the avatar slot, its Matrix locator and the file go together")
	}

	_, err := p.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin'),($1,platform_id(),'support')`, p.admin)
	require.NoError(t, err)
	marks(t, room, func() {
		require.NoError(t, p.svc.ActorLifecycle.Park(p.as(p.admin), actor, app.ParkActorRequest{Mode: app.ParkKept}))
	})

	var guest, guestRoom uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_guest_graph('Mark guest','',now()+interval '1 hour')`).Scan(&guest))
	guestRoom = convRoom(t, p.pool, peer, other, false)
	_, err = p.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, guest, guestRoom)
	require.NoError(t, err)
	member, _ := convOtherActor(t, p.pool, "mark-member", "Mark Member")
	marks(t, guestRoom, func() {
		upgraded, err := p.store.UpgradeOfferGuest(ctx, guest, member)
		require.NoError(t, err)
		require.True(t, upgraded)
	})
}

// A direct or group room shows an actor without a role too: a ban outlives the banned member's credential. So a
// continuing sync reads the room again after the banned actor's rename, new avatar, parking and restore (#325, #22);
// another room is kept. An erasure blanks a departed member's rows without a new one, so a blanked message counts as
// unread no more: a continuing sliding sync sends the room with its new count and no old event, as with Synapse's erasure
// a client keeps a body it holds, and every later read gets the blank.
func TestRoomChangeMarksReachActorsWithoutARole(t *testing.T) {
	p := newProducerFixture(t)
	ctx := t.Context()
	viewer, _ := convOtherActor(t, p.pool, "shown-viewer", "Shown Viewer")
	other, _ := convOtherActor(t, p.pool, "shown-other", "Shown Other")
	unrelated := convRoom(t, p.pool, viewer, other, false)
	_, err := p.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin'),($1,platform_id(),'support')`, p.admin)
	require.NoError(t, err)
	member := func(room, actor uuid.UUID, membership string, at int64) {
		t.Helper()
		_, err := p.pool.Exec(ctx, `WITH gone AS (DELETE FROM credential WHERE actor_id=$2 AND resource_id=$1)
 INSERT INTO message(scope_id,kind_id,sender_id,state_key,payload,origin_server_ts)
 SELECT $1,t.id,$3,$2::text,jsonb_build_object('membership',$4::text,'refs',jsonb_build_object('actors',jsonb_build_array($2::uuid),'subjects','[]'::jsonb)),
   $5::bigint
 FROM attribute_type t WHERE t.namespace='native' AND t.name='member' AND t.kind='message'`, room, actor, viewer, membership, at)
		require.NoError(t, err)
	}
	continuing := func(t *testing.T, room uuid.UUID, write func()) map[uuid.UUID]bool {
		t.Helper()
		first, err := p.store.ReadConversationSync(p.as(viewer), app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}})
		require.NoError(t, err)
		served := make(map[uuid.UUID][]uuid.UUID, len(first.Rooms))
		for _, delivered := range first.Rooms {
			served[delivered.ID] = nil
		}
		require.Contains(t, served, room)
		write()
		next, err := p.store.ReadConversationSync(p.as(viewer), app.ConversationSyncRead{ConversationRooms: []uuid.UUID{},
			Since: &first.Next, KeepDelivered: true, DeliveredMembers: served})
		require.NoError(t, err)
		require.False(t, next.Reread[unrelated], "a room that does not show the actor is kept")
		return next.Reread
	}
	rereads := func(t *testing.T, room uuid.UUID, write func()) {
		t.Helper()
		require.True(t, continuing(t, room, write)[room], "the continuing sync reads the room that shows the actor")
	}

	banned, _ := convOtherActor(t, p.pool, "shown-banned", "Shown Banned")
	room := convRoom(t, p.pool, viewer, banned, false)
	member(room, banned, "ban", 1)
	rereads(t, room, func() {
		require.NoError(t, p.svc.Actor.UpdateActor(p.as(banned), app.UpdateActorInput{ID: banned,
			Profile: &app.ProfilePatch{DisplayName: ptr("Renamed Banned")}}))
	})
	var bucket uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, banned).Scan(&bucket))
	avatar := p.upload(t, bucket, banned, "image/png", 400, 400)
	rereads(t, room, func() {
		_, err := (&app.FileAttachService{Repository: p.store}).Attach(p.as(banned),
			app.FileAttachment{Owner: banned, File: avatar, Destination: "avatar"})
		require.NoError(t, err)
	})
	rereads(t, room, func() {
		require.NoError(t, p.svc.ActorLifecycle.Park(p.as(p.admin), banned, app.ParkActorRequest{Mode: app.ParkKept}))
	})
	rereads(t, room, func() { require.NoError(t, p.svc.ActorLifecycle.Restore(p.as(p.admin), banned)) })

	departed, _ := convOtherActor(t, p.pool, "shown-departed", "Shown Departed")
	left := convRoom(t, p.pool, viewer, departed, false)
	_, err = p.pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,1,'{"body":"Scrubbed later","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type t WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`, left, departed)
	require.NoError(t, err)
	member(left, departed, "leave", 2)
	var system uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "marks.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	store := p.store.WithNativeRoster(postgres.ReadNativeRosterHolders)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store, Presence: store, MaxTimeout: 30 * time.Second}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.Sliding(r, store, nil, nil) })
	identity := app.MessageIdentity{DeviceID: "marks-device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
	session := matrixclient.WithSession(app.WithMessageIdentity(p.as(viewer), identity),
		matrixclient.Session{ActorID: viewer, DeviceID: identity.DeviceID, Authority: identity.Authority})
	type slidingRoom struct {
		Notifications *int `json:"notification_count"`
		Timeline      []json.RawMessage
	}
	sliding := func(pos string) (string, map[string]slidingRoom) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(session, http.MethodPost,
			"/_matrix/client/unstable/org.matrix.simplified_msc3575/sync?pos="+url.QueryEscape(pos),
			strings.NewReader(`{"conn_id":"marks","lists":{"all":{"ranges":[[0,9]],"timeline_limit":1,"required_state":[["m.room.name",""]]}}}`)))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out struct {
			Pos   string
			Rooms map[string]slidingRoom
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out.Pos, out.Rooms
	}
	pos, rooms := sliding("")
	require.NotNil(t, rooms[ids.Room(left)].Notifications)
	require.Equal(t, 1, *rooms[ids.Room(left)].Notifications, "the departed member's text is unread")
	require.NoError(t, p.svc.ActorLifecycle.Park(p.as(p.admin), departed, app.ParkActorRequest{Mode: app.ParkScrub}))
	_, rooms = sliding(pos)
	require.Contains(t, rooms, ids.Room(left), "the continuing sync sends the room whose unread count the erasure changed")
	require.NotNil(t, rooms[ids.Room(left)].Notifications)
	require.Zero(t, *rooms[ids.Room(left)].Notifications, "a blanked message counts as unread no more")
	require.Empty(t, rooms[ids.Room(left)].Timeline, "no old event is sent again")
	require.NotContains(t, rooms, ids.Room(unrelated), "a room the erasure does not concern is kept")
	var bodies int64
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE sender_id=$1 AND payload-ARRAY['refs']<>'{}'`,
		departed).Scan(&bodies))
	require.Zero(t, bodies, "every later read gets the blanked body")
}
