package postgres

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeRosterHoldersFollowConversationCredentials(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	creator, viewer, outsider := creationTestActors(t, pool)
	owner := conversationCreateActor(t.Context(), creator)
	conversations := app.ConversationService{Rooms: store}
	direct, err := conversations.CreateConversation(owner, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	group, err := conversations.CreateConversation(owner, app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	rosters := app.NativeMembershipService{Repository: store}
	viewerCtx := conversationCreateActor(t.Context(), viewer)
	rooms, err := rosters.Memberships(viewerCtx, app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{direct, group}})
	require.NoError(t, err)
	require.Len(t, rooms, 2)
	for _, room := range rooms {
		require.True(t, room.Joined)
		require.Equal(t, 2, room.JoinedCount)
		want, redact := map[uuid.UUID]int{creator: 100}, 50
		if room.RoomID == direct {
			want[viewer], redact = 100, 101
		}
		require.Equal(t, redact, room.PowerLevels.Redact, "no party of a direct room removes what the other one sent")
		require.Equal(t, want, room.PowerLevels.Users)
		require.NotContains(t, room.PowerLevels.Users, outsider)
	}
}

func TestNativePublicForumRosterFollowsLiveParticipationAndCurrentRead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	viewer, poster, departed := creationTestActors(t, pool)
	parked, bystander, author := creationTestActors(t, pool)
	var post, room uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',e.id,NULL,'Public roster fixture',p_created_by=>$1),'text'
 FROM entity e WHERE e.entity_type='forum_category' ORDER BY e.id LIMIT 1 RETURNING id`, author).Scan(&post); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','discussion_privacy',ROW('string',NULL,NULL,'public')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Public roster fixture',p_created_by=>$2),'comments') RETURNING id`,
			post, author).Scan(&room)
	}))

	insert := func(ts int64, sender uuid.UUID, kind string, key *string, content map[string]any) {
		t.Helper()
		content["refs"] = map[string][]uuid.UUID{"actors": {sender}, "subjects": {}}
		payload, err := json.Marshal(content)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,state_key,payload)
 SELECT $1,t.id,$2,$3,$4,$5 FROM attribute_type t WHERE t.namespace='native' AND t.name=$6 AND t.kind='message'`,
			room, sender, ts, key, payload, kind)
		require.NoError(t, err)
	}
	for i, sender := range []uuid.UUID{viewer, poster, departed, parked} {
		insert(int64(i+1), sender, "text", nil, map[string]any{"body": "Fixture post"})
	}
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, author)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,relation_id,relation_kind,payload)
 SELECT $1,t.id,$2,6,m.id,'annotation',$3 FROM message m,attribute_type t
 WHERE m.scope_id=$1 AND m.origin_server_ts=1 AND t.namespace='native' AND t.kind='message' AND t.name='reaction'`,
		room, bystander, `{"key":"+1"}`)
	require.NoError(t, err)
	service := &app.NativeMembershipService{Repository: store}
	bound := conversationCreateActor(ctx, viewer)
	query := app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{room}}
	roster := func(memberQuery app.RoomMembershipQuery, want ...uuid.UUID) {
		t.Helper()
		rows, err := service.Memberships(bound, memberQuery)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.True(t, rows[0].Readable)
		require.True(t, rows[0].Joined)
		require.Equal(t, len(want), rows[0].JoinedCount)
		actual := make([]uuid.UUID, len(rows[0].Members))
		for i, member := range rows[0].Members {
			actual[i] = member.ActorID
		}
		require.ElementsMatch(t, want, actual)
	}
	roster(query, viewer, poster, departed, parked, author)
	bystanderCtx := conversationCreateActor(ctx, bystander)
	rows, err := service.Memberships(bystanderCtx, app.RoomMembershipQuery{ActorID: bystander, RoomIDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Readable, "an audience member can read without appearing in someone else's roster")
	require.Equal(t, 50, rows[0].PowerLevels.Users[author], "a moderator needs no posting history to appear")

	// A retained leave event excludes a historical poster from the current roster.
	key := departed.String()
	insert(5, departed, "member", &key, map[string]any{"membership": "leave"})
	parking := parkedCredentialFixture{pool: pool, actor: parked}
	tx := parking.begin(t)
	parking.snapshot(t, tx)
	_, err = tx.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 OR resource_id=$1`, parked)
	require.NoError(t, err)
	require.NoError(t, parking.finishParking(ctx, tx))
	require.NoError(t, tx.Commit(ctx))
	roster(query, viewer, poster, author)
	lazy := query
	lazy.Lazy = true
	lazy.RequestedMembers = []uuid.UUID{author}
	lazy.TimelineSenders = map[uuid.UUID][]uuid.UUID{room: {poster, departed, parked, bystander}}
	roster(lazy, viewer, poster, author)

	anon := app.WithActor(ctx, app.ActorContext{Anonymous: true})
	rows, err = service.Memberships(anon, app.RoomMembershipQuery{ActorID: entity.AnonymousActorID, RoomIDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Readable)
	require.Empty(t, rows[0].Members, "anonymous READ does not enumerate the public roster")

	ids := matrixclient.MatrixIDs{Server: "forum-roster.test"}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	sync := &app.NativeSyncService{Snapshots: NativeSyncSnapshots{Store: store, Readers: func(bound *Store) app.SyncReaders {
		projection := &app.NativeProjectionService{Repository: bound}
		computed := &app.NativeComputedStateService{Projection: projection, Descendants: bound.NativeHierarchy()}
		return app.SyncReaders{Projection: projection, Membership: &app.NativeMembershipService{Repository: bound},
			Profiles: bound.NativeSyncProfiles(),
			Renderer: matrixclient.SyncStates{IDs: ids, Computed: matrixclient.ComputedStateEvents{IDs: ids, Source: computed}}}
	}}}
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(), Sync: sync}
	hierarchy := &app.NativeHierarchyService{Tree: store, Projection: store, Membership: service}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.HierarchyRoutes(hierarchy)(r)
		routes.ConversationStrictRoutes(store, nil)(r)
		routes.ConversationPeekRoutes(store)(r)
	})
	roomPath := func(id uuid.UUID) string { return "/rooms/" + url.PathEscape(ids.Room(id)) }
	rootPath, membersPath := "/v1"+roomPath(room)+"/hierarchy", "/v3"+roomPath(room)+"/members"
	getAs := func(actor uuid.UUID, path string, status int, result any) {
		t.Helper()
		requestCtx := matrixclient.WithSession(conversationCreateActor(ctx, actor), matrixclient.Session{ActorID: actor})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(requestCtx, http.MethodGet, "/_matrix/client"+path, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), result))
	}
	get := func(path string, status int, result any) {
		t.Helper()
		getAs(viewer, path, status, result)
	}
	var rootResponse map[string]any
	get(rootPath, http.StatusOK, &rootResponse)
	require.Len(t, rootResponse["rooms"], 1)
	var members struct{ Chunk []rosterTestEvent }
	get(membersPath, http.StatusOK, &members)
	require.ElementsMatch(t, []string{ids.User(viewer), ids.User(poster), ids.User(author)}, rosterTestMembers(members.Chunk))

	_, err = pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'author')::authz_scalar
 WHERE entity_id=$1 AND fact_id='discussion_privacy'`, post)
	require.NoError(t, err)
	// The author value removes the discussion's public grant. The room is still
	// readable where the declared forum inheritance independently grants READ.
	get(rootPath, http.StatusOK, &rootResponse)
	get(membersPath, http.StatusOK, &members)
	require.ElementsMatch(t, []string{ids.User(viewer), ids.User(poster), ids.User(author)}, rosterTestMembers(members.Chunk))
	getAs(author, rootPath, http.StatusOK, &rootResponse)
	getAs(author, membersPath, http.StatusOK, &members)
	require.ElementsMatch(t, []string{ids.User(viewer), ids.User(poster), ids.User(author)}, rosterTestMembers(members.Chunk))

	updates, member := nativeWriterRoom(t, pool)
	var space, owner uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT s.id,s.created_by FROM entity r JOIN entity s ON r.parent_id=s.id WHERE r.id=$1`, updates).
		Scan(&space, &owner))
	var buckets int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM storage_bucket WHERE entity_id IN ($1,$2)`,
		room, updates).Scan(&buckets))
	require.Equal(t, 2, buckets, "forum comments and private Updates each own a bucket")
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'member'),($2,$3,'member')`, poster, bystander, space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,1,$3 FROM attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'`,
		updates, poster, `{"body":"Earlier Updates post"}`)
	require.NoError(t, err)
	posterCtx := conversationCreateActor(ctx, poster)
	posterView, err := service.Memberships(posterCtx, app.RoomMembershipQuery{ActorID: poster, RoomIDs: []uuid.UUID{updates}})
	require.NoError(t, err)
	require.Len(t, posterView, 1)
	require.Equal(t, -1, posterView[0].PowerLevels.Users[poster], "the historical poster is read-only today")
	spaceHierarchy := "/v1" + roomPath(space) + "/hierarchy"
	updatesMembers := "/v3" + roomPath(updates) + "/members"
	var spaceTree struct {
		Rooms []struct {
			ID string `json:"room_id"`
		} `json:"rooms"`
	}
	getAs(member, spaceHierarchy, http.StatusOK, &spaceTree)
	require.Len(t, spaceTree.Rooms, 2)
	require.Equal(t, ids.Room(updates), spaceTree.Rooms[1].ID)
	getAs(member, updatesMembers, http.StatusOK, &members)
	require.ElementsMatch(t, []string{ids.User(member), ids.User(poster), ids.User(owner)}, rosterTestMembers(members.Chunk))
	var forbiddenSpace map[string]any
	get(spaceHierarchy, http.StatusNotFound, &forbiddenSpace)
	get(updatesMembers, http.StatusForbidden, &forbiddenSpace)
	require.NotContains(t, forbiddenSpace, "chunk")
	type classicSync struct {
		Rooms struct {
			Join map[string]json.RawMessage
		}
	}
	var memberSync, outsiderSync classicSync
	named := "/v3/sync?" + url.Values{"io.alkemio.rooms": {ids.Room(space), ids.Room(updates), ids.Room(room)}}.Encode()
	getAs(member, named, http.StatusOK, &memberSync)
	require.Contains(t, memberSync.Rooms.Join, ids.Room(space))
	require.Contains(t, memberSync.Rooms.Join, ids.Room(updates))
	get(named, http.StatusOK, &outsiderSync)
	require.Contains(t, outsiderSync.Rooms.Join, ids.Room(room))
	require.NotContains(t, outsiderSync.Rooms.Join, ids.Room(space))
	require.NotContains(t, outsiderSync.Rooms.Join, ids.Room(updates))

	conversations := &app.ConversationService{Rooms: store}
	private, err := conversations.CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	roster(app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{private}}, viewer, author)
	privateRoot, privateMembers := "/v1"+roomPath(private)+"/hierarchy", "/v3"+roomPath(private)+"/members"
	get(privateRoot, http.StatusOK, &rootResponse)
	require.Len(t, rootResponse["rooms"], 1)
	leave := &app.NativeConversationLeaveService{Repository: store}
	require.NoError(t, leave.Leave(bound, private))

	rows, err = service.Memberships(bound, app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{private}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].Readable)
	require.Empty(t, rows[0].Members)
	var denied map[string]any
	get(privateRoot, http.StatusNotFound, &denied)
	require.Equal(t, "M_NOT_FOUND", denied["errcode"])
	get(privateMembers, http.StatusForbidden, &denied)
	require.Equal(t, "M_FORBIDDEN", denied["errcode"])
	require.NotContains(t, denied, "chunk")
}
