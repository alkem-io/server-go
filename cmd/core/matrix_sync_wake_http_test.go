package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

type matrixWakePollKey struct{}

type matrixWakePoll struct {
	snapshots  atomic.Int32
	statements atomic.Int32
	policies   atomic.Int32 // typing and send policy reads
	mu         sync.Mutex
	summaries  []int // the rooms each read's NativeSyncConversationRooms names
	first      chan struct{}
	done       chan struct{}
	recorder   *httptest.ResponseRecorder
	cancel     context.CancelFunc
}

type matrixWakeTracer struct{}

func (matrixWakeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if poll, ok := ctx.Value(matrixWakePollKey{}).(*matrixWakePoll); ok {
		poll.statements.Add(1)
		switch {
		case strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot "):
			poll.snapshots.Add(1)
		case strings.HasPrefix(data.SQL, "-- name: NativeMessageSendAllowed "):
			poll.policies.Add(1)
		case strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationRooms "):
			if rooms, ok := data.Args[1].([]uuid.UUID); ok { // (sliding, joined_ids)
				poll.mu.Lock()
				poll.summaries = append(poll.summaries, len(rooms))
				poll.mu.Unlock()
			}
		case data.SQL == "commit" && poll.snapshots.Load() == 1:
			select {
			case poll.first <- struct{}{}:
			default:
			}
		}
	}
	return ctx
}

func (matrixWakeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func startMatrixWakePoll(t *testing.T, stack matrixMediaStack, token string, named ...uuid.UUID) *matrixWakePoll {
	t.Helper()
	path := "/_matrix/client/v3/sync?set_presence=offline"
	for _, room := range named {
		path += "&io.alkemio.rooms=" + url.QueryEscape(stack.ids.Room(room))
	}
	initial := stack.call(t, stack.core, http.MethodGet, path, token, "", nil, http.StatusOK)
	var position struct {
		Next string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(initial, &position))
	require.NotEmpty(t, position.Next)
	return longMatrixWakePoll(t, stack, token, http.MethodGet, path+"&timeout=30000&since="+url.QueryEscape(position.Next), "")
}

// startSlidingWakePoll is startMatrixWakePoll for a sliding sync with the given request body.
func startSlidingWakePoll(t *testing.T, stack matrixMediaStack, token, body string) *matrixWakePoll {
	t.Helper()
	const path = "/_matrix/client/unstable/org.matrix.simplified_msc3575/sync"
	initial := stack.call(t, stack.core, http.MethodPost, path, token, "application/json", []byte(body), http.StatusOK)
	var position struct{ Pos string }
	require.NoError(t, json.Unmarshal(initial, &position))
	require.NotEmpty(t, position.Pos)
	return longMatrixWakePoll(t, stack, token, http.MethodPost, path+"?timeout=30000&pos="+url.QueryEscape(position.Pos), body)
}

// longMatrixWakePoll sends a waiting sync and returns once it has read its first snapshot.
func longMatrixWakePoll(t *testing.T, stack matrixMediaStack, token, method, path, body string) *matrixWakePoll {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	poll := &matrixWakePoll{first: make(chan struct{}, 1), done: make(chan struct{}), recorder: httptest.NewRecorder(), cancel: cancel}
	t.Cleanup(func() {
		cancel()
		<-poll.done
	})
	request := httptest.NewRequestWithContext(context.WithValue(ctx, matrixWakePollKey{}, poll), method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	go func() {
		defer close(poll.done)
		stack.core.ServeHTTP(poll.recorder, request)
	}()
	select {
	case <-poll.first:
	case <-poll.done:
		select {
		case <-poll.first: // a sync that answers at once has read its snapshot before it returned
		default:
			t.Fatalf("sync returned before its first read: %s", poll.recorder.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sync did not read its first snapshot")
	}
	return poll
}

func (p *matrixWakePoll) expectRoom(t *testing.T, room string, start time.Time) {
	t.Helper()
	select {
	case <-p.done:
		t.Logf("sync delivered in %s", time.Since(start))
		require.Less(t, time.Since(start), time.Second)
		require.Equal(t, http.StatusOK, p.recorder.Code, "%s", p.recorder.Body)
		var result struct {
			Rooms struct{ Join map[string]json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(p.recorder.Body.Bytes(), &result))
		require.Contains(t, result.Rooms.Join, room, "%s", p.recorder.Body)
	case <-time.After(time.Second):
		t.Fatal("the current sync did not wake within a second of the committed write")
	}
}

func TestMatrixSyncTargetsCommitWakes(t *testing.T) {
	// Serial: asserts wall time.
	f := newProducerFixture(t)
	ctx := t.Context()
	alice, aSubject := convOtherActor(t, f.pool, "wake-alice", "Wake Alice")
	bob, bSubject := convOtherActor(t, f.pool, "wake-bob", "Wake Bob")
	writer, wSubject := convOtherActor(t, f.pool, "wake-writer", "Wake Writer")
	roomA := convRoom(t, f.pool, writer, f.member, false)
	roomB := convRoom(t, f.pool, writer, alice, false)
	_, err := f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')", bob, roomB)
	require.NoError(t, err)
	var updates uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Wake updates',p_created_by=>$2),'updates') RETURNING id`, f.space, f.admin).Scan(&updates))
	org := createRoomOrganization(t, f.pool, bob)

	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "WAKE-ALICE"},
		"bob":      {Subject: bSubject, RequesterID: bob, EffectiveID: bob, DeviceID: "WAKE-BOB"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "WAKE-WRITER"},
	})
	require.Eventually(t, func() bool {
		var n int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&n)
		return err == nil && n == 1
	}, 5*time.Second, 10*time.Millisecond)

	a, b := startMatrixWakePoll(t, stack, "alice"), startMatrixWakePoll(t, stack, "bob")
	text := []byte(`{"msgtype":"m.text","body":"wake witness"}`)
	stack.send(t, roomA, "other-room", text, http.StatusOK)
	require.Never(t, func() bool { return a.snapshots.Load() != 1 || b.snapshots.Load() != 1 },
		150*time.Millisecond, 10*time.Millisecond, "room A must not re-read either room B waiter")
	finishRoomB := time.Now()
	stack.send(t, roomB, "watched-room", text, http.StatusOK)
	a.expectRoom(t, stack.ids.Room(roomB), finishRoomB)
	b.expectRoom(t, stack.ids.Room(roomB), finishRoomB)
	require.EqualValues(t, 2, a.snapshots.Load())
	require.EqualValues(t, 2, b.snapshots.Load())

	setCreateRoomContact(t, f.pool, alice, "any_registered")
	_, err = f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')", writer, roomA)
	require.NoError(t, err)
	a = startMatrixWakePoll(t, stack, "alice")
	finishRoomInvite := time.Now()
	stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(roomA))+"/invite",
		"uploader", "application/json", []byte(fmt.Sprintf(`{"user_id":%q}`, stack.ids.User(alice))), http.StatusOK)
	a.expectRoom(t, stack.ids.Room(roomA), finishRoomInvite)

	invite := inviteMatrixWakeHolder(t, f, alice, "member")
	a, b = startMatrixWakePoll(t, stack, "alice", updates), startMatrixWakePoll(t, stack, "bob")
	finishInvite := time.Now()
	acceptMatrixWakeInvite(t, f, alice, invite)
	a.expectRoom(t, stack.ids.Room(updates), finishInvite)
	require.EqualValues(t, 1, b.snapshots.Load(), "the user grant only wakes that user")
	b.cancel()
	<-b.done

	a = startMatrixWakePoll(t, stack, "alice")
	f.createPost(t, "Wake post", map[string]any{})
	require.Never(t, func() bool { return a.snapshots.Load() != 1 }, 150*time.Millisecond, 10*time.Millisecond,
		"a new room wakes no sync: none holds it before its client names it")

	// Alice is an associate of the organization: that role does not act for it, so its grants never reach her.
	_, err = f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate')", alice, org)
	require.NoError(t, err)
	invite = inviteMatrixWakeHolder(t, f, org, "lead")
	b = startMatrixWakePoll(t, stack, "bob")
	acceptMatrixWakeInvite(t, f, bob, invite)
	require.Eventually(t, func() bool { return b.snapshots.Load() == 2 }, time.Second, 10*time.Millisecond,
		"an organization grant wakes its admin, whose role acts for it, for a current verdict")
	require.Never(t, func() bool { return a.snapshots.Load() != 1 }, 150*time.Millisecond, 10*time.Millisecond,
		"an organization grant wakes only the users whose role acts for the organization, not its associates")
}

// A continuing classic sync reads the state of only the rooms changed after its position (#325): a room with a new row,
// or one a change that leaves no row marked, such as a group's new name, a member's new display name or the reader's
// tags. It keeps the other rooms as delivered, on its first read and on a woken one.
func TestMatrixSyncReadsOnlyTheChangedRooms(t *testing.T) {
	f := newProducerFixture(t)
	ctx := t.Context()
	alice, aSubject := convOtherActor(t, f.pool, "delta-alice", "Delta Alice")
	writer, wSubject := convOtherActor(t, f.pool, "delta-writer", "Delta Writer")
	other, _ := convOtherActor(t, f.pool, "delta-other", "Delta Other")
	rooms := make([]uuid.UUID, 5)
	for i := range rooms {
		rooms[i] = convRoom(t, f.pool, writer, alice, i == 4) // a direct room among them: m.direct keeps its peer
	}
	convRoom(t, f.pool, other, alice, false) // a sixth room, without the writer
	_, err := f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')", writer, rooms[1])
	require.NoError(t, err)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "DELTA-ALICE"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "DELTA-WRITER"},
	})
	summaries := func(p *matrixWakePoll) []int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return slices.Clone(p.summaries)
	}
	next := func(p *matrixWakePoll) string {
		var body struct {
			Next string `json:"next_batch"`
		}
		require.NoError(t, json.Unmarshal(p.recorder.Body.Bytes(), &body))
		return body.Next
	}
	// continued answers alice's sync from the position at once, as a client does after a response.
	continued := func(position string) *matrixWakePoll {
		p := longMatrixWakePoll(t, stack, "alice", http.MethodGet,
			"/_matrix/client/v3/sync?set_presence=offline&timeout=0&since="+url.QueryEscape(position), "")
		<-p.done
		require.Equal(t, http.StatusOK, p.recorder.Code, "%s", p.recorder.Body)
		return p
	}

	a := startMatrixWakePoll(t, stack, "alice")
	start := time.Now()
	stack.send(t, rooms[0], "delta-message", []byte(`{"msgtype":"m.text","body":"delta"}`), http.StatusOK)
	a.expectRoom(t, stack.ids.Room(rooms[0]), start)
	require.Equal(t, []int{1}, summaries(a), "the first read reads no room's state, the woken one only the room with the new row")
	// The response kept the other rooms' delivered state, so the next poll from its position finds nothing to send:
	// no room taken for left, no state sent again.
	waiting := longMatrixWakePoll(t, stack, "alice", http.MethodGet,
		"/_matrix/client/v3/sync?set_presence=offline&timeout=30000&since="+url.QueryEscape(next(a)), "")
	require.Never(t, func() bool {
		select {
		case <-waiting.done:
			return true
		default:
			return false
		}
	}, 300*time.Millisecond, 10*time.Millisecond, "the poll after a partial response waits: %s", waiting.recorder.Body)
	require.Empty(t, summaries(waiting), "the next request reads no room's state")
	// A sync that names one of the reader's conversations reads it, and once: it waits too.
	named := startMatrixWakePoll(t, stack, "alice", rooms[0])
	require.Never(t, func() bool {
		select {
		case <-named.done:
			return true
		default:
			return false
		}
	}, 300*time.Millisecond, 10*time.Millisecond, "a sync naming a conversation waits: %s", named.recorder.Body)
	require.Equal(t, []int{1}, summaries(named), "it reads only the named room")
	named.cancel()
	<-named.done

	start = time.Now()
	stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(rooms[1]))+"/state/m.room.name",
		"uploader", "application/json", []byte(`{"name":"Delta name"}`), http.StatusOK)
	waiting.expectRoom(t, stack.ids.Room(rooms[1]), start)
	require.Contains(t, waiting.recorder.Body.String(), "Delta name")
	require.Equal(t, []int{1}, summaries(waiting), "a new name leaves no row: its mark reads that room again, and only it")

	require.NoError(t, f.svc.Actor.UpdateActor(f.as(writer), app.UpdateActorInput{ID: writer,
		Profile: &app.ProfilePatch{DisplayName: ptr("Delta Renamed Writer")}}))
	renamed := continued(next(waiting))
	require.Equal(t, []int{5}, summaries(renamed), "a member's new display name marks the rooms where it holds a role")
	require.Equal(t, 5, strings.Count(renamed.recorder.Body.String(), `"displayname":"Delta Renamed Writer"`), "%s", renamed.recorder.Body)

	stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/user/"+url.PathEscape(stack.ids.User(alice))+
		"/rooms/"+url.PathEscape(stack.ids.Room(rooms[2]))+"/tags/u.delta", "alice", "application/json", []byte(`{}`), http.StatusOK)
	tagged := continued(next(renamed))
	require.Equal(t, []int{1}, summaries(tagged), "the reader's tag marks its room")
	var body struct {
		Rooms struct{ Join map[string]json.RawMessage }
	}
	require.NoError(t, json.Unmarshal(tagged.recorder.Body.Bytes(), &body))
	require.Len(t, body.Rooms.Join, 1, "%s", tagged.recorder.Body)
	require.Contains(t, string(body.Rooms.Join[stack.ids.Room(rooms[2])]), "u.delta")

	stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/user/"+url.PathEscape(stack.ids.User(alice))+
		"/rooms/"+url.PathEscape(stack.ids.Room(rooms[3]))+"/account_data/m.marked_unread", "alice", "application/json",
		[]byte(`{"unread":true}`), http.StatusOK)
	flagged := continued(next(tagged))
	require.Equal(t, []int{1}, summaries(flagged), "the reader's marked-unread flag marks its room")
	var flaggedBody struct {
		Rooms struct{ Join map[string]json.RawMessage }
	}
	require.NoError(t, json.Unmarshal(flagged.recorder.Body.Bytes(), &flaggedBody))
	require.Len(t, flaggedBody.Rooms.Join, 1, "%s", flagged.recorder.Body)
	require.Contains(t, string(flaggedBody.Rooms.Join[stack.ids.Room(rooms[3])]), `"type":"m.marked_unread"`)

	// The presence of a member of kept rooms only is still read: a peer's presence goes out with the next response.
	stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/sync?set_presence=online", "uploader", "", nil, http.StatusOK)
	present := continued(next(flagged))
	require.Empty(t, summaries(present), "a peer's presence reads no room's state")
	var presence struct {
		Presence struct {
			Events []struct {
				Sender  string
				Content struct{ Presence string }
			}
		}
	}
	require.NoError(t, json.Unmarshal(present.recorder.Body.Bytes(), &presence))
	require.Contains(t, presence.Presence.Events, struct {
		Sender  string
		Content struct{ Presence string }
	}{stack.ids.User(writer), struct{ Presence string }{"online"}}, "%s", present.recorder.Body)
}

// A long-polling classic sync that names a content room the reader can READ only through its space (a post's comment
// room, on which the reader holds no credential) is woken by a message in that room and delivers it. This holds on the
// poll that continues from the initial sync and on one that continues from a partial (delta) response; in both the
// woken read reads the named room and keeps the reader's conversation as delivered.
func TestMatrixSyncNamedContentRoomWakesAndDelivers(t *testing.T) {
	f := newProducerFixture(t)
	ctx := t.Context()
	reader, rSubject := convOtherActor(t, f.pool, "content-reader", "Content Reader")
	writer, wSubject := convOtherActor(t, f.pool, "content-writer", "Content Writer")
	convRoom(t, f.pool, writer, reader, false) // a conversation the delta read keeps
	post := f.createPost(t, "Content wake post", map[string]any{})
	var comments uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT r.id FROM room r JOIN entity e ON e.id=r.id WHERE e.parent_id=$1`, post).Scan(&comments))
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"reader":   {Subject: rSubject, RequesterID: reader, EffectiveID: reader, DeviceID: "CONTENT-READER"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "CONTENT-WRITER"},
	})
	require.Eventually(t, func() bool {
		var n int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&n)
		return err == nil && n == 1
	}, 5*time.Second, 10*time.Millisecond)
	path := "/_matrix/client/v3/sync?set_presence=offline&io.alkemio.rooms=" + url.QueryEscape(stack.ids.Room(comments))
	outside := stack.call(t, stack.core, http.MethodGet, path, "reader", "", nil, http.StatusOK)
	require.NotContains(t, string(outside), stack.ids.Room(comments), "outside the space the named room is not served")
	for _, actor := range []uuid.UUID{reader, writer} {
		_, err := f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')", actor, f.space)
		require.NoError(t, err)
	}
	var held bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2)`,
		reader, comments).Scan(&held))
	require.False(t, held, "the reader holds no credential on the room: its READ comes from the space")
	summaries := func(p *matrixWakePoll) []int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return slices.Clone(p.summaries)
	}

	first := startMatrixWakePoll(t, stack, "reader", comments)
	start := time.Now()
	event := stack.send(t, comments, "content-wake-1", []byte(`{"msgtype":"m.text","body":"content wake"}`), http.StatusOK)
	first.expectRoom(t, stack.ids.Room(comments), start)
	require.Contains(t, first.recorder.Body.String(), event)
	require.Equal(t, []int{1, 1}, summaries(first), "the first and the woken read read the named room alone")

	var position struct {
		Next string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(first.recorder.Body.Bytes(), &position))
	continued := longMatrixWakePoll(t, stack, "reader", http.MethodGet, path+"&timeout=30000&since="+url.QueryEscape(position.Next), "")
	start = time.Now()
	event = stack.send(t, comments, "content-wake-2", []byte(`{"msgtype":"m.text","body":"content wake again"}`), http.StatusOK)
	continued.expectRoom(t, stack.ids.Room(comments), start)
	require.Contains(t, continued.recorder.Body.String(), event)
	require.Equal(t, []int{1, 1}, summaries(continued), "after a partial response the named room is read and the conversation kept")
}

// A typing change wakes only the syncs holding its room, on every Core, and a wake for typing alone reads no
// snapshot: the waiter answers, classic and sliding, from the typists in the typing store. A typist renewing its
// typing runs no statement beyond its request's admission, reads no typing policy and publishes nothing, and a typist's
// expiry answers the waiters by their own timers. The syncs wait on a second Core; typing goes through either.
func TestMatrixSyncTypingWakesOnlyItsRoom(t *testing.T) {
	f := newProducerFixture(t)
	alice, aSubject := convOtherActor(t, f.pool, "typing-alice", "Typing Alice")
	writer, wSubject := convOtherActor(t, f.pool, "typing-writer", "Typing Writer")
	roomA := convRoom(t, f.pool, writer, f.member, false)
	roomB := convRoom(t, f.pool, writer, alice, false)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	// Counted as Core serves: every connection prepared and the whole pool open before the first request, so no counted
	// request opens one. A connection opened in a request runs its setup under that request's context (#428).
	cfg.AfterConnect, cfg.MinConns = pgscope.PrepareConnection, cfg.MaxConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, prepareFloor(t.Context(), pool, time.Minute))
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "TYPING-ALICE"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "TYPING-WRITER"},
	})
	other := stack
	other.core = stack.replica(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	probe := uuid.New() // a room no sync holds, to show the counting subscriber is live
	var published, probed atomic.Int32
	go redisadapter.RunTypingWakes(t.Context(), rdb, func(room uuid.UUID) {
		switch room {
		case roomB:
			published.Add(1)
		case probe:
			probed.Add(1)
		}
	}, zap.NewNop())
	probes := redisadapter.NewTyping(rdb, time.Minute)
	require.Eventually(t, func() bool {
		require.NoError(t, probes.Set(t.Context(), probe, writer, "PROBE", time.Now().Add(time.Second), true))
		return probed.Load() > 0
	}, 5*time.Second, 50*time.Millisecond, "the counting subscriber is live")
	typing := func(core http.Handler, room uuid.UUID, on bool) (policies, statements int32) { // of the request
		counted := &matrixWakePoll{first: make(chan struct{}, 1)}
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/typing/" + url.PathEscape(stack.ids.User(writer))
		request := httptest.NewRequestWithContext(context.WithValue(t.Context(), matrixWakePollKey{}, counted), http.MethodPut, path,
			strings.NewReader(fmt.Sprintf(`{"typing":%t,"timeout":30000}`, on)))
		request.Header.Set("Authorization", "Bearer uploader")
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		core.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code, "%s", recorder.Body)
		return counted.policies.Load(), counted.statements.Load()
	}
	typists := func(p *matrixWakePoll) []string {
		var result struct {
			Rooms struct {
				Join map[string]struct {
					Ephemeral struct {
						Events []struct {
							Type    string
							Content struct {
								UserIDs []string `json:"user_ids"`
							}
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(p.recorder.Body.Bytes(), &result))
		for _, event := range result.Rooms.Join[stack.ids.Room(roomB)].Ephemeral.Events {
			if event.Type == "m.typing" {
				return event.Content.UserIDs
			}
		}
		t.Fatalf("no typing for room B: %s", p.recorder.Body)
		return nil
	}
	waiting := func(what string, polls ...*matrixWakePoll) {
		statements := make([]int32, len(polls))
		for i, p := range polls {
			statements[i] = p.statements.Load()
		}
		require.Never(t, func() bool {
			for i, p := range polls {
				select {
				case <-p.done:
					return true
				default:
					if p.statements.Load() != statements[i] {
						return true
					}
				}
			}
			return false
		}, 200*time.Millisecond, 10*time.Millisecond, what)
	}
	answered := func(p *matrixWakePoll, what string) {
		select {
		case <-p.done:
		case <-time.After(time.Second):
			t.Fatal(what)
		}
		require.Equal(t, http.StatusOK, p.recorder.Code, "%s", p.recorder.Body)
		require.EqualValues(t, 1, p.snapshots.Load(), "a typing-only wake reads no snapshot")
	}

	var want int32 // room B's publishes, each a start or a stop of the writer
	change := func(on bool) {
		policies, _ := typing(stack.core, roomB, on)
		require.EqualValues(t, 1, policies, "a start or a stop reads the room's typing policy")
		want++
	}
	// A stop by an actor who is not typing ends before the policy read: its statements are the request's admission.
	policies, admission := typing(other.core, roomB, false)
	require.Zero(t, policies, "a stop by an actor who is not typing reads no policy")
	require.Equal(t, want, published.Load(), "and publishes nothing")
	counted := func(what string) {
		require.Eventually(t, func() bool { return published.Load() == want }, time.Second, 10*time.Millisecond, what)
	}

	// The first answer also shows the second Core's typing subscription is live before room A is tried. Each attempt
	// waits on a fresh poll, begun while the writer is not typing, and the writer only starts: the answer can only be
	// that start.
	var first *matrixWakePoll
	for deadline := time.Now().Add(5 * time.Second); ; {
		require.True(t, time.Now().Before(deadline), "typing in the waiter's room answers it")
		first = startMatrixWakePoll(t, other, "alice")
		change(true)
		select {
		case <-first.done:
		case <-time.After(100 * time.Millisecond):
			first.cancel()
			<-first.done
			change(false)
			continue
		}
		break
	}
	answered(first, "typing on one Core answers a waiter of its room on the other")
	require.Equal(t, []string{stack.ids.User(writer)}, typists(first))
	counted("each start and stop publishes its room once")

	poll := startMatrixWakePoll(t, other, "alice")
	slidingBody := fmt.Sprintf(`{"room_subscriptions":{%q:{}},"extensions":{"typing":{"enabled":true}}}`, stack.ids.Room(roomB))
	sliding := startSlidingWakePoll(t, other, "alice", slidingBody)
	typing(stack.core, roomA, true)
	waiting("typing in room A neither wakes nor reads for a waiter of room B", poll, sliding)
	policies, statements := typing(other.core, roomB, true)
	require.Zero(t, policies, "a renewal reads no policy from the database")
	require.Equal(t, admission, statements, "a renewal runs no statement beyond its admission")
	waiting("a typist renewing its typing reads no statement and keeps every waiter waiting", poll, sliding)
	require.Equal(t, want, published.Load(), "a renewal publishes nothing")
	change(false)
	answered(poll, "a typist leaving room B answers its classic waiter")
	require.Empty(t, typists(poll))
	answered(sliding, "a typist leaving room B answers its sliding waiter")
	require.Contains(t, sliding.recorder.Body.String(), `"user_ids":[]`)
	counted("a typist leaving publishes once")

	// A typist who leaves without a stop drops out when its typing expires. Nothing publishes an expiry: each waiter's
	// own timer at the earliest typist expiry it showed answers it, with no snapshot read.
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(roomB)) + "/typing/" + url.PathEscape(stack.ids.User(writer))
	expires := time.Now().Add(3 * time.Second)
	stack.call(t, stack.core, http.MethodPut, path, "uploader", "application/json", []byte(`{"typing":true,"timeout":3000}`), http.StatusOK)
	want++
	counted("a start publishes its room")
	poll, sliding = startMatrixWakePoll(t, other, "alice"), startSlidingWakePoll(t, other, "alice", slidingBody)
	waiting("a waiter that has seen the typist waits", poll, sliding)
	time.Sleep(time.Until(expires))
	answered(poll, "a typist's expiry answers its classic waiter")
	require.Empty(t, typists(poll))
	answered(sliding, "a typist's expiry answers its sliding waiter")
	require.Contains(t, sliding.recorder.Body.String(), `"user_ids":[]`)
	require.Equal(t, want, published.Load(), "an expiry publishes nothing")
}

// A private read marker wakes only its owner, on every Core (S17). Written through a second Core, it answers the owner's
// sync waiting on the first and leaves another member's sync there waiting, until a message in the room answers that one.
func TestMatrixSyncPrivateMarkerWakesOnlyItsOwnerAcrossCores(t *testing.T) {
	f := newProducerFixture(t)
	alice, aSubject := convOtherActor(t, f.pool, "marker-alice", "Marker Alice")
	writer, wSubject := convOtherActor(t, f.pool, "marker-writer", "Marker Writer")
	room := convRoom(t, f.pool, writer, alice, false)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "MARKER-ALICE"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "MARKER-WRITER"},
	})
	other := stack
	other.core = stack.replica(t)
	require.Eventually(t, func() bool {
		var n int
		err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&n)
		return err == nil && n == 2
	}, 5*time.Second, 10*time.Millisecond, "each Core listens on its own connection")
	text := []byte(`{"msgtype":"m.text","body":"marker witness"}`)
	event := other.send(t, room, "marker-original", text, http.StatusOK)

	member := startMatrixWakePoll(t, stack, "alice")
	owner := startMatrixWakePoll(t, stack, "uploader")
	finish := time.Now()
	marker := fmt.Appendf(nil, `{"m.fully_read":%q,"m.read.private":%q}`, event, event)
	other.call(t, other.core, http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(other.ids.Room(room))+"/read_markers",
		"uploader", "application/json", marker, http.StatusOK)
	owner.expectRoom(t, stack.ids.Room(room), finish)
	require.Never(t, func() bool { return member.snapshots.Load() > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"another member's private marker wakes no other sync")

	finish = time.Now()
	other.send(t, room, "marker-message", text, http.StatusOK)
	member.expectRoom(t, stack.ids.Room(room), finish)
}

func inviteMatrixWakeHolder(t *testing.T, f *producerFixture, holder uuid.UUID, role string) uuid.UUID {
	t.Helper()
	answer := f.do(t, f.admin, `mutation($space:UUID!,$input:InviteInput!){invite(resource:$space,input:$input){outcome request{id}}}`,
		map[string]any{"space": f.space, "input": map[string]any{"actors": []uuid.UUID{holder}, "roles": []string{role}}})
	require.Empty(t, answer.Errors)
	var result struct {
		Invite []struct {
			Outcome string
			Request struct{ ID uuid.UUID }
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	require.Len(t, result.Invite, 1)
	require.Equal(t, "SENT", result.Invite[0].Outcome)
	require.NotEqual(t, uuid.Nil, result.Invite[0].Request.ID)
	return result.Invite[0].Request.ID
}

func acceptMatrixWakeInvite(t *testing.T, f *producerFixture, holder, request uuid.UUID) {
	t.Helper()
	answer := f.do(t, holder, `mutation($id:UUID!){respondToRequest(id:$id,event:"ACCEPT"){request{state}}}`, map[string]any{"id": request})
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), `"state":"ACCEPTED"`)
	t.Logf("accept sends: %d SQL, %d controls", answer.Extensions.SQLQueries, answer.Extensions.SQLControls)
}
