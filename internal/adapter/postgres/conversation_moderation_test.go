package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixConversationModerationProjectsCanonicalStateAndCredentials(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	admin, member, candidate := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: store}
	formed := func(invitee uuid.UUID, direct bool) uuid.UUID {
		t.Helper()
		id, err := formation.CreateConversation(conversationCreateActor(ctx, admin), app.CreateConversationInput{
			Direct: direct, Invitees: []uuid.UUID{invitee},
		})
		require.NoError(t, err)
		return id
	}
	group, direct := formed(member, false), formed(candidate, true)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' ORDER BY id LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "moderation.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	moderation := &matrixclient.ConversationModerationHandler{Conversations: &app.ConversationModerationService{Rooms: store},
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
	sync := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, Deliveries: store,
		Sync: &app.NativeSyncService{Snapshots: NativeSyncSnapshots{Store: store, Readers: func(bound *Store) app.SyncReaders {
			projection := &app.NativeProjectionService{Repository: bound}
			return app.SyncReaders{
				Projection: projection, Membership: &app.NativeMembershipService{Repository: bound},
				Profiles: bound.NativeSyncProfiles(),
				Renderer: matrixclient.SyncStates{IDs: ids, Computed: matrixclient.ComputedStateEvents{
					IDs: ids, Source: &app.NativeComputedStateService{Projection: projection, Descendants: bound.NativeHierarchy()},
				}},
			}
		}}}}
	leave := &matrixclient.LeaveRoomHandler{Conversations: &app.NativeConversationLeaveService{Repository: store},
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		moderation.Routes(r)
		sync.ConversationStrictRoutes(store, nil)(r)
		sync.ConversationPeekRoutes(store)(r)
		leave.Routes(r)
	})
	req := func(actor uuid.UUID, method, path, body string, status int) []byte {
		t.Helper()
		requestCtx := ctx
		if actor != uuid.Nil {
			requestCtx = conversationCreateActor(ctx, actor)
			identity, _ := app.MessageIdentityFrom(requestCtx)
			identity.DeviceID = "moderation-fixture"
			requestCtx = app.WithMessageIdentity(requestCtx, identity)
			requestCtx = matrixclient.WithSession(requestCtx, matrixclient.Session{
				ActorID: actor, DeviceID: identity.DeviceID, Authority: identity.Authority,
			})
		}
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, httptest.NewRequestWithContext(requestCtx, method, "/_matrix/client/v3"+path, strings.NewReader(body)))
		require.Equal(t, status, reply.Code, "%s: %s", path, reply.Body)
		return reply.Body.Bytes()
	}
	roomPath := func(room uuid.UUID, suffix string) string { return "/rooms/" + url.PathEscape(ids.Room(room)) + suffix }
	membership := func(actor uuid.UUID) string { return fmt.Sprintf(`{"user_id":%q,"reason":"fixture"}`, ids.User(actor)) }
	namePath := roomPath(group, "/state/m.room.name")
	req(uuid.Nil, http.MethodPut, namePath, `{"name":"Forbidden"}`, http.StatusUnauthorized)
	req(admin, http.MethodPut, "/rooms/invalid/state/m.room.name", `{"name":"Rejected"}`, http.StatusBadRequest)
	req(admin, http.MethodPut, roomPath(admin, "/state/m.room.name"), `{"name":"Not a room"}`, http.StatusForbidden)
	req(admin, http.MethodPut, namePath, strings.Repeat("x", 1025), http.StatusRequestEntityTooLarge)
	req(candidate, http.MethodPut, namePath, `{"name":"Forbidden"}`, http.StatusForbidden)
	req(member, http.MethodPut, namePath, `{"name":"Forbidden"}`, http.StatusForbidden)
	req(admin, http.MethodPut, namePath, `{"name":null}`, http.StatusBadRequest)
	req(admin, http.MethodPut, namePath, `{"name":"ab"}`, http.StatusBadRequest)
	req(admin, http.MethodPut, roomPath(direct, "/state/m.room.name"), `{"name":"Direct name"}`, http.StatusForbidden)

	const name = "Current group name"
	var update struct {
		EventID string `json:"event_id"`
	}
	require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, namePath+"/", `{"name":"  Current group name "}`, http.StatusOK), &update))
	require.NotEmpty(t, update.EventID)
	syncBody := req(member, http.MethodGet, "/sync", "", http.StatusOK)
	require.Contains(t, string(syncBody), fmt.Sprintf(`"content":{"name":%q},"event_id":%q`, name, update.EventID))
	require.NotContains(t, string(req(candidate, http.MethodGet, "/sync", "", http.StatusOK)), ids.Room(group))

	avatar := roomPath(group, "/state/m.room.avatar")
	req(admin, http.MethodPut, avatar, `{"url":"https://wrong.test/image"}`, http.StatusBadRequest)
	req(admin, http.MethodPut, avatar, `{"url":null}`, http.StatusBadRequest)
	req(admin, http.MethodPut, avatar, `{"room_id":"other"}`, http.StatusBadRequest)
	req(admin, http.MethodPut, avatar, fmt.Sprintf(`{"url":%q}`, ids.Media(uuid.New())), http.StatusNotFound)
	var bucket uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, admin).Scan(&bucket))
	setAvatar := func() uuid.UUID {
		t.Helper()
		locator := uuid.New()
		digest := sha256.Sum256(locator[:])
		_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,32,true)`, digest[:], locator.String())
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,$2,$3,'image/png',32,'avatar','{"format":"png","format_version":1}',$4)`, locator, bucket, digest[:], admin)
		require.NoError(t, err)
		require.NoError(t, store.CompleteMatrixUpload(conversationCreateActor(ctx, admin), app.UploadClaims{FileID: locator, Bucket: bucket}, locator, ids.Media(locator)))
		require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, avatar, fmt.Sprintf(`{"url":%q,"info":{}}`, ids.Media(locator)), http.StatusOK), &update))
		return locator
	}
	first := setAvatar()
	require.Contains(t, string(req(member, http.MethodGet, "/sync", "", http.StatusOK)),
		fmt.Sprintf(`"content":{"url":%q},"event_id":%q`, ids.Media(first), update.EventID))
	replacement := setAvatar()
	syncBody = req(member, http.MethodGet, "/sync", "", http.StatusOK)
	require.Contains(t, string(syncBody), fmt.Sprintf(`"content":{"url":%q},"event_id":%q`, ids.Media(replacement), update.EventID))
	require.NotContains(t, string(syncBody), ids.Media(first))
	var snapshot struct {
		Next string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(syncBody, &snapshot))
	require.NotEmpty(t, snapshot.Next)
	// The photo does not need the name: clearing the name keeps the row and its photo.
	stored := func(room uuid.UUID) (name *string, photo bool) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT display_name,avatar_file_id IS NOT NULL FROM profile WHERE entity_id=$1`, room).Scan(&name, &photo))
		return name, photo
	}
	storedName := func() *string {
		t.Helper()
		name, _ := stored(group)
		return name
	}
	req(admin, http.MethodPut, namePath, `{"name":""}`, http.StatusOK)
	cleared, hasAvatar := stored(group)
	require.Nil(t, cleared)
	require.True(t, hasAvatar)
	req(admin, http.MethodPut, namePath, fmt.Sprintf(`{"name":%q}`, name), http.StatusOK)
	require.NoError(t, json.Unmarshal(req(member, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK), &snapshot))
	require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, avatar, `{}`, http.StatusOK), &update))
	require.NotEmpty(t, update.EventID)
	syncBody = req(member, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK)
	require.Contains(t, string(syncBody), fmt.Sprintf(`"content":{},"event_id":%q`, update.EventID))

	// An empty name clears the name and keeps the row: the group returns to dynamic naming, and a new name can be set again.
	nameState := roomPath(group, "/state/m.room.name")
	for _, empty := range []string{`{"name":"   "}`, `{"name":""}`} {
		require.JSONEq(t, fmt.Sprintf(`{"name":%q}`, name), string(req(member, http.MethodGet, nameState, "", http.StatusOK)))
		require.NoError(t, json.Unmarshal(syncBody, &snapshot))
		adminSnapshot := snapshot
		require.NoError(t, json.Unmarshal(req(admin, http.MethodGet, "/sync", "", http.StatusOK), &adminSnapshot))
		req(member, http.MethodPut, namePath, empty, http.StatusForbidden)
		require.Equal(t, name, *storedName(), "a member without UPDATE cannot clear the name")
		require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, namePath, empty, http.StatusOK), &update))
		require.NotEmpty(t, update.EventID)
		require.Nil(t, storedName())
		req(member, http.MethodGet, nameState, "", http.StatusNotFound)
		// Each member sees the group named after the other member.
		adminBody := req(admin, http.MethodGet, "/sync?since="+url.QueryEscape(adminSnapshot.Next), "", http.StatusOK)
		require.Contains(t, string(adminBody), fmt.Sprintf(`"summary":{"m.heroes":[%q]`, ids.User(member)))
		syncBody = req(member, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK)
		require.Contains(t, string(syncBody), fmt.Sprintf(`"content":{"name":""},"event_id":%q`, update.EventID))
		require.Contains(t, string(syncBody), fmt.Sprintf(`"summary":{"m.heroes":[%q]`, ids.User(admin)))
		require.NoError(t, json.Unmarshal(syncBody, &snapshot))
		// Clearing a group that has no name succeeds and changes nothing.
		req(admin, http.MethodPut, namePath, empty, http.StatusOK)
		require.Nil(t, storedName())
		req(admin, http.MethodPut, namePath, `{"name":"ab"}`, http.StatusBadRequest)
		req(admin, http.MethodPut, namePath, `{"name":null}`, http.StatusBadRequest)
		require.Nil(t, storedName())
		require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, namePath, fmt.Sprintf(`{"name":%q}`, name), http.StatusOK), &update))
		syncBody = req(member, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK)
		require.Contains(t, string(syncBody), fmt.Sprintf(`"content":{"name":%q},"event_id":%q`, name, update.EventID))
		require.NotContains(t, string(syncBody), `"summary"`)
	}
	// A topic does not need the name either: clearing the name keeps the topic.
	withTopic, err := formation.CreateConversation(conversationCreateActor(ctx, admin), app.CreateConversationInput{
		Invitees: []uuid.UUID{member}, Name: "Topic group", Topic: "Fixture topic",
	})
	require.NoError(t, err)
	req(admin, http.MethodPut, roomPath(withTopic, "/state/m.room.name"), `{"name":""}`, http.StatusOK)
	var topicName *string
	var topic string
	require.NoError(t, pool.QueryRow(ctx, `SELECT display_name,tagline FROM profile WHERE entity_id=$1`, withTopic).Scan(&topicName, &topic))
	require.Nil(t, topicName)
	require.Equal(t, "Fixture topic", topic)

	const contact = `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$1)::authz_scalar WHERE entity_id=$2 AND fact_id='contact'`
	invite, kick := roomPath(group, "/invite"), roomPath(group, "/kick")
	req(admin, http.MethodPost, invite, `{"user_id":"foreign","reason":null}`, http.StatusBadRequest)
	req(admin, http.MethodPost, invite, `{"user_id":"foreign"}`, http.StatusBadRequest)
	req(admin, http.MethodPost, invite, membership(admin), http.StatusBadRequest)
	req(admin, http.MethodPost, invite, membership(uuid.New()), http.StatusForbidden)
	req(member, http.MethodPost, invite, membership(candidate), http.StatusForbidden)
	_, err = pool.Exec(ctx, contact, "nobody", candidate)
	require.NoError(t, err)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusForbidden)
	_, err = pool.Exec(ctx, contact, "any_registered", candidate)
	require.NoError(t, err)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusOK)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusOK)
	assertConversationRole(t, pool, group, candidate, "member")
	initial := req(candidate, http.MethodGet, "/sync", "", http.StatusOK)
	require.Contains(t, string(initial), ids.Room(group))
	require.NoError(t, json.Unmarshal(initial, &snapshot))
	require.NotEmpty(t, snapshot.Next)

	req(member, http.MethodPost, kick, membership(admin), http.StatusForbidden)
	setPower := func(actor uuid.UUID, level int) string {
		var sync struct {
			Rooms struct {
				Join map[string]struct {
					State struct {
						Events []struct {
							Type    string
							Content map[string]any
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(req(admin, http.MethodGet, "/sync", "", http.StatusOK), &sync))
		for _, event := range sync.Rooms.Join[ids.Room(group)].State.Events {
			if event.Type != "m.room.power_levels" {
				continue
			}
			event.Content["users"].(map[string]any)[ids.User(actor)] = level
			raw, err := json.Marshal(event.Content)
			require.NoError(t, err)
			return string(raw)
		}
		t.Fatal("group sync omitted power levels")
		return ""
	}
	powerPath := roomPath(group, "/state/m.room.power_levels")
	promotion := setPower(member, 100)
	req(member, http.MethodPut, powerPath, promotion, http.StatusForbidden)
	req(admin, http.MethodPut, roomPath(direct, "/state/m.room.power_levels"), promotion, http.StatusForbidden)
	req(admin, http.MethodPut, powerPath, `{}`, http.StatusBadRequest)
	req(admin, http.MethodPut, powerPath, `{`, http.StatusBadRequest)
	req(admin, http.MethodPut, powerPath, strings.Replace(promotion, ids.User(member), "@outside:another.test", 1), http.StatusBadRequest)
	req(admin, http.MethodPut, powerPath, setPower(uuid.New(), 100), http.StatusBadRequest)
	req(admin, http.MethodPut, powerPath, setPower(member, 50), http.StatusBadRequest)
	req(admin, http.MethodPut, powerPath, strings.Replace(promotion, `"invite":100`, `"invite":0`, 1), http.StatusBadRequest)
	require.NoError(t, json.Unmarshal(req(admin, http.MethodPut, powerPath+"/", promotion, http.StatusOK), &update))
	assertConversationRole(t, pool, group, member, "admin")
	require.Contains(t, string(req(member, http.MethodGet, "/sync", "", http.StatusOK)), update.EventID)
	req(admin, http.MethodPost, kick, membership(member), http.StatusForbidden)
	req(admin, http.MethodPut, powerPath, setPower(member, 0), http.StatusOK)
	assertConversationRole(t, pool, group, member, "member")
	// A role switch changes no membership, so it records no member event.
	var memberEvents int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message m JOIN attribute_type t ON t.id=m.kind_id
 WHERE t.namespace='native' AND t.name='member' AND m.scope_id=$1 AND m.state_key=$2::text`, group, member).Scan(&memberEvents))
	require.Zero(t, memberEvents)
	req(member, http.MethodPost, invite, membership(candidate), http.StatusForbidden)
	candidateCtx := conversationCreateActor(ctx, candidate)
	for _, tag := range []string{app.MatrixMutedTag, "m.favourite"} {
		require.NoError(t, store.SetMatrixRoomTag(candidateCtx, group, tag, &app.MatrixRoomTag{}))
	}
	req(admin, http.MethodPost, kick, membership(candidate), http.StatusOK)
	req(admin, http.MethodPost, kick, membership(candidate), http.StatusForbidden)
	var after struct {
		Rooms struct {
			Leave map[string]json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(req(candidate, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK), &after))
	departure := string(after.Rooms.Leave[ids.Room(group)])
	require.Contains(t, departure, `"membership":"leave"`)
	require.Contains(t, departure, fmt.Sprintf(`"sender":%q`, ids.User(admin)))
	require.Contains(t, departure, fmt.Sprintf(`"state_key":%q`, ids.User(candidate)))
	req(candidate, http.MethodGet, roomPath(group, "/messages?dir=b"), "", http.StatusForbidden)
	require.NotContains(t, string(req(candidate, http.MethodGet, "/sync", "", http.StatusOK)), ids.Room(group))

	ban, unban := roomPath(group, "/ban"), roomPath(group, "/unban")
	req(admin, http.MethodPost, roomPath(direct, "/ban"), membership(candidate), http.StatusForbidden)
	req(admin, http.MethodPost, unban, membership(candidate), http.StatusForbidden)
	req(admin, http.MethodPost, unban, membership(uuid.New()), http.StatusForbidden)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusOK)
	// Issue #391: on an initial sync after removal and re-addition, the member event a client applies last for the
	// person, state first and then the timeline, is their join with their face, for them and for a lazy-loading member.
	for _, viewer := range []struct {
		actor  uuid.UUID
		filter string
	}{
		{candidate, `{"room":{"timeline":{"limit":20}}}`},
		{admin, `{"room":{"timeline":{"limit":20},"state":{"lazy_load_members":true}}}`},
	} {
		body := req(viewer.actor, http.MethodGet, "/sync?filter="+url.QueryEscape(viewer.filter), "", http.StatusOK)
		last, departed := lastMemberEvent(t, body, ids.Room(group), ids.User(candidate))
		require.True(t, departed, "the timeline keeps the removal")
		require.Equal(t, "join", last["membership"])
		require.Equal(t, "Conversation Member", last["displayname"])
	}
	// History names the member in both of their joins, the first addition and the re-addition, in either direction.
	for _, dir := range []string{"b", "f"} {
		var history struct {
			Chunk []struct {
				Type     string
				StateKey *string `json:"state_key"`
				Content  map[string]any
			}
		}
		require.NoError(t, json.Unmarshal(req(admin, http.MethodGet, roomPath(group, "/messages?limit=50&dir="+dir), "", http.StatusOK), &history))
		joins := 0
		for _, event := range history.Chunk {
			if event.Type == "m.room.member" && event.StateKey != nil && *event.StateKey == ids.User(candidate) && event.Content["membership"] == "join" {
				joins++
				require.Equal(t, "Conversation Member", event.Content["displayname"], dir)
			}
		}
		require.Equal(t, 2, joins, dir)
	}
	tags, err := store.ReadMatrixRoomTags(candidateCtx, group)
	require.NoError(t, err)
	require.JSONEq(t, `{"tags":{"m.favourite":{}}}`, string(tags))
	initial = req(candidate, http.MethodGet, "/sync", "", http.StatusOK)
	require.NoError(t, json.Unmarshal(initial, &snapshot))
	req(member, http.MethodPost, ban, membership(candidate), http.StatusForbidden)
	req(admin, http.MethodPost, ban, membership(candidate), http.StatusOK)
	var bannedCredentials int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE resource_id=$1 AND actor_id=$2`, group, candidate).Scan(&bannedCredentials))
	require.Zero(t, bannedCredentials)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusForbidden)
	require.NoError(t, json.Unmarshal(req(candidate, http.MethodGet, "/sync?since="+url.QueryEscape(snapshot.Next), "", http.StatusOK), &after))
	require.Contains(t, string(after.Rooms.Leave[ids.Room(group)]), `"membership":"ban"`)
	require.Contains(t, string(req(admin, http.MethodGet, "/sync", "", http.StatusOK)), `"membership":"ban"`)
	req(candidate, http.MethodGet, roomPath(group, "/messages?dir=b"), "", http.StatusForbidden)
	req(admin, http.MethodPost, unban, membership(candidate), http.StatusOK)
	req(admin, http.MethodPost, invite, membership(candidate), http.StatusOK)
	assertConversationRole(t, pool, group, candidate, "member")
	require.Contains(t, string(req(candidate, http.MethodGet, "/sync", "", http.StatusOK)), ids.Room(group))

	req(admin, http.MethodPost, roomPath(direct, "/kick"), membership(candidate), http.StatusForbidden)
	req(admin, http.MethodPost, roomPath(direct, "/invite"), membership(member), http.StatusForbidden)
	require.NoError(t, store.SetMatrixRoomTag(candidateCtx, direct, app.MatrixMutedTag, &app.MatrixRoomTag{}))
	require.NoError(t, store.SetMatrixRoomTag(candidateCtx, direct, app.MatrixMentionsOnlyTag, &app.MatrixRoomTag{}))
	req(candidate, http.MethodPost, roomPath(direct, "/leave"), `{}`, http.StatusOK)
	state, err := store.ReadMatrixPushState(candidateCtx)
	require.NoError(t, err)
	require.Empty(t, state.MutedRooms)
	require.Empty(t, state.MentionsOnlyRooms) // #375: leaving ends the room's mentions-only level with its mute
	req(admin, http.MethodPost, roomPath(direct, "/invite"), membership(candidate), http.StatusOK)
	assertConversationRole(t, pool, direct, candidate, "admin")
	require.NoError(t, store.SetMatrixRoomTag(candidateCtx, direct, app.MatrixAllMessagesTag, &app.MatrixRoomTag{}))
	state, err = store.ReadMatrixPushState(candidateCtx)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{direct}, state.AllMessagesRooms)
	// Issue #391, the direct path: a member who leaves and starts the direct conversation again gets the old room
	// back, and on an initial sync their last member event, state first and then the timeline, is their join.
	req(candidate, http.MethodPost, roomPath(direct, "/leave"), `{}`, http.StatusOK)
	state, err = store.ReadMatrixPushState(candidateCtx)
	require.NoError(t, err)
	require.Empty(t, state.AllMessagesRooms, "leaving ends the room's all-messages level too")
	rejoined, err := formation.CreateConversation(conversationCreateActor(ctx, candidate),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{admin}})
	require.NoError(t, err)
	require.Equal(t, direct, rejoined)
	assertConversationRole(t, pool, direct, candidate, "admin")
	last, departed := lastMemberEvent(t, req(candidate, http.MethodGet, "/sync?filter="+url.QueryEscape(`{"room":{"timeline":{"limit":20}}}`), "", http.StatusOK),
		ids.Room(direct), ids.User(candidate))
	require.True(t, departed, "the timeline keeps the departure")
	require.Equal(t, "join", last["membership"])
	require.Equal(t, "Conversation Member", last["displayname"])
	var profiles int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE entity_id=$1`, direct).Scan(&profiles))
	require.Zero(t, profiles)
}

// lastMemberEvent reads a classic sync's room as a client applies it, state then timeline, and returns the content of
// the last member event for user and whether the timeline holds a leave for them.
func lastMemberEvent(t *testing.T, body []byte, room, user string) (last map[string]any, departed bool) {
	t.Helper()
	type events struct {
		Events []struct {
			Type     string
			StateKey *string `json:"state_key"`
			Content  map[string]any
		}
	}
	var sync struct {
		Rooms struct {
			Join map[string]struct{ State, Timeline events }
		}
	}
	require.NoError(t, json.Unmarshal(body, &sync))
	joined, ok := sync.Rooms.Join[room]
	require.True(t, ok, "the room is joined")
	for i, section := range []events{joined.State, joined.Timeline} {
		for _, event := range section.Events {
			if event.Type == "m.room.member" && event.StateKey != nil && *event.StateKey == user {
				last = event.Content
				departed = departed || i == 1 && event.Content["membership"] == "leave"
			}
		}
	}
	return last, departed
}

func TestMatrixGroupInviteCountsAllLiveCredentialHoldersAtLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	admin, member, candidate := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: store}
	acting := conversationCreateActor(ctx, admin)
	group, err := formation.CreateConversation(acting, app.CreateConversationInput{Invitees: []uuid.UUID{member}})
	require.NoError(t, err)
	var secondCandidate uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for i := 0; i < 97; i++ {
			actor, err := formationActorFixture(ctx, tx)
			if err != nil {
				return err
			}
			role := "member"
			if i == 0 {
				role = "admin"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3)`, actor, group, role); err != nil {
				return err
			}
		}
		var err error
		secondCandidate, err = formationActorFixture(ctx, tx)
		return err
	}))
	moderation := &app.ConversationModerationService{Rooms: store}
	_, err = moderation.Update(ctx, app.ConversationUpdate{Room: group, Change: app.ConversationInvite, Target: candidate})
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = moderation.Update(acting, app.ConversationUpdate{Change: app.ConversationInvite, Target: candidate})
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = moderation.Update(acting, app.ConversationUpdate{Room: group, Target: candidate})
	require.ErrorIs(t, err, domain.ErrInvalid)

	_, err = moderation.Update(acting, app.ConversationUpdate{Room: group, Change: app.ConversationInvite, Target: candidate})
	require.NoError(t, err)
	_, err = moderation.Update(acting, app.ConversationUpdate{Room: group, Change: app.ConversationInvite, Target: secondCandidate})
	require.ErrorIs(t, err, domain.ErrInvalid)
	var members int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(DISTINCT actor_id) FROM credential WHERE resource_id=$1`, group).Scan(&members))
	require.Equal(t, app.MaxConversationMembers, members)
	_, err = moderation.Update(acting, app.ConversationUpdate{Room: group, Change: app.ConversationInvite, Target: member})
	require.NoError(t, err, "an existing member can be invited again at capacity")
}

func TestMatrixModerationRollsBackStateAndCredentialsOnPersistenceFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	admin, member, candidate := creationTestActors(t, pool)
	actor := conversationCreateActor(ctx, admin)
	formation := &app.ConversationService{Rooms: store}
	const original = "Original group"
	room, err := formation.CreateConversation(actor, app.CreateConversationInput{Invitees: []uuid.UUID{member}, Name: original})
	require.NoError(t, err)
	rename := app.ConversationUpdate{Room: room, Change: app.ConversationRename, Name: "Alternate group"}
	invite := app.ConversationUpdate{Room: room, Change: app.ConversationInvite, Target: candidate}
	kick := app.ConversationUpdate{Room: room, Change: app.ConversationKick, Target: member}
	roster, err := store.Memberships(actor, app.RoomMembershipQuery{ActorID: admin, RoomIDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Len(t, roster, 1)
	powers := roster[0].ProjectedPowerLevels(admin)
	powers.Users[member] = 100
	promote := app.ConversationUpdate{Room: room, Change: app.ConversationPowerLevels, Powers: powers}
	assertOriginal := func(t *testing.T) {
		t.Helper()
		var name string
		var memberGranted, candidateGranted, memberEventStored bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT display_name,
  EXISTS(SELECT FROM credential WHERE resource_id=$1 AND actor_id=$2 AND role::text='member'),
  EXISTS(SELECT FROM credential WHERE resource_id=$1 AND actor_id=$3),
  EXISTS(SELECT FROM message WHERE scope_id=$1 AND state_key IN ($2::uuid::text,$3::uuid::text))
 FROM profile WHERE entity_id=$1`, room, member, candidate).Scan(&name, &memberGranted, &candidateGranted, &memberEventStored))
		require.Equal(t, original, name)
		require.True(t, memberGranted)
		require.False(t, candidateGranted)
		require.False(t, memberEventStored)
	}
	for _, tc := range []struct {
		query  string
		update app.ConversationUpdate
	}{
		{"ConversationModerationRoom", rename},
		{"NotifyConversationUpdate", rename},
		{"ConversationInviteCandidate", invite},
		{"ConversationMembershipChanged", invite},
		{"GrantConversationRole", invite},
		{"RecordNativeConversationMembership", invite},
		{"ConversationTargetCanGrant", kick},
		{"RevokeConversationRole", kick},
		{"ConversationMembershipChanged", kick},
		{"RecordNativeConversationMembership", kick},
		{"NativeRosterRooms", promote},
		{"GrantConversationRole", promote},
		{"ConversationMembershipChanged", promote},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.update.Change, tc.query), func(t *testing.T) {
			requestCtx, cancel := context.WithCancel(conversationCreateActor(t.Context(), admin))
			defer cancel()
			trace := &c3Step4CancelQuery{needle: "-- name: " + tc.query + " ", cancel: cancel}
			cfg := pool.Config()
			cfg.ConnConfig.Tracer = trace
			traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			service := app.ConversationModerationService{Rooms: registeredStore(t, pgscope.New(traced)).WithNativeRoster(ReadNativeRosterHolders)}
			_, err = service.Update(requestCtx, tc.update)
			require.Error(t, err)
			require.True(t, trace.fired.Load(), "the target statement must really be interrupted")
			assertOriginal(t)
		})
	}
	_, err = pool.Exec(ctx, `UPDATE attribute_type SET name='member_unavailable'
 WHERE namespace='native' AND name='member' AND kind='message'`)
	require.NoError(t, err)
	service := app.ConversationModerationService{Rooms: store}
	_, err = service.Update(actor, kick)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = service.Update(actor, invite)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	assertOriginal(t)
}
