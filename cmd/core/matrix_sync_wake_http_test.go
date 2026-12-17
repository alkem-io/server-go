package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type matrixWakePollKey struct{}

type matrixWakePoll struct {
	snapshots   atomic.Int32
	projections atomic.Int32
	statements  atomic.Int32
	first       chan struct{}
	done        chan struct{}
	recorder    *httptest.ResponseRecorder
	cancel      context.CancelFunc
}

type matrixWakeTracer struct{}

func (matrixWakeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if poll, ok := ctx.Value(matrixWakePollKey{}).(*matrixWakePoll); ok {
		poll.statements.Add(1)
		switch {
		case strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot "):
			poll.snapshots.Add(1)
		case strings.HasPrefix(data.SQL, "-- name: NativeProjectedNodes "):
			poll.projections.Add(1)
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

func startMatrixWakePoll(t *testing.T, stack matrixMediaStack, token string) *matrixWakePoll {
	t.Helper()
	const path = "/_matrix/client/v3/sync?set_presence=offline"
	initial := stack.call(t, stack.core, http.MethodGet, path, token, "", nil, http.StatusOK)
	var position struct {
		Next string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(initial, &position))
	require.NotEmpty(t, position.Next)
	ctx, cancel := context.WithCancel(t.Context())
	poll := &matrixWakePoll{first: make(chan struct{}, 1), done: make(chan struct{}), recorder: httptest.NewRecorder(), cancel: cancel}
	t.Cleanup(func() {
		cancel()
		<-poll.done
	})
	request := httptest.NewRequestWithContext(context.WithValue(ctx, matrixWakePollKey{}, poll), http.MethodGet,
		path+"&timeout=30000&since="+url.QueryEscape(position.Next), http.NoBody)
	request.Header.Set("Authorization", "Bearer "+token)
	go func() {
		defer close(poll.done)
		stack.core.ServeHTTP(poll.recorder, request)
	}()
	select {
	case <-poll.first:
	case <-poll.done:
		t.Fatalf("sync returned before its first read: %s", poll.recorder.Body)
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
	a, b = startMatrixWakePoll(t, stack, "alice"), startMatrixWakePoll(t, stack, "bob")
	finishInvite := time.Now()
	acceptMatrixWakeInvite(t, f, alice, invite)
	a.expectRoom(t, stack.ids.Room(updates), finishInvite)
	require.EqualValues(t, 1, b.snapshots.Load(), "the user grant only wakes that user")
	b.cancel()
	<-b.done

	a = startMatrixWakePoll(t, stack, "alice")
	finishPost := time.Now()
	post := f.createPost(t, "Wake post", map[string]any{})
	var comments uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT id FROM entity WHERE parent_id=$1 AND entity_type='room'", post).Scan(&comments))
	a.expectRoom(t, stack.ids.Room(comments), finishPost)

	a = startMatrixWakePoll(t, stack, "alice")
	finishSubspace := time.Now()
	child := createExplorerSearchSpace(t, f)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT r.id FROM room r JOIN entity e USING (id)
 WHERE e.parent_id=$1 AND r.kind='updates'`, child).Scan(&updates))
	a.expectRoom(t, stack.ids.Room(updates), finishSubspace)

	invite = inviteMatrixWakeHolder(t, f, org, "lead")
	b = startMatrixWakePoll(t, stack, "bob")
	acceptMatrixWakeInvite(t, f, bob, invite)
	require.Eventually(t, func() bool { return b.snapshots.Load() == 2 }, time.Second, 10*time.Millisecond,
		"an organization grant must wake a waiting principal for a current verdict")
}

// A typing change wakes only the syncs watching its room, and a wake for typing alone reads no snapshot: the
// waiter answers from the typists in the typing store.
func TestMatrixSyncTypingWakesOnlyItsRoom(t *testing.T) {
	f := newProducerFixture(t)
	alice, aSubject := convOtherActor(t, f.pool, "typing-alice", "Typing Alice")
	writer, wSubject := convOtherActor(t, f.pool, "typing-writer", "Typing Writer")
	roomA := convRoom(t, f.pool, writer, f.member, false)
	roomB := convRoom(t, f.pool, writer, alice, false)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "TYPING-ALICE"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "TYPING-WRITER"},
	})
	typing := func(room uuid.UUID, on bool) {
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/typing/" + url.PathEscape(stack.ids.User(writer))
		stack.call(t, stack.core, http.MethodPut, path, "uploader", "application/json", fmt.Appendf(nil, `{"typing":%t,"timeout":30000}`, on), http.StatusOK)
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
	waiting := func(p *matrixWakePoll, what string) {
		statements := p.statements.Load()
		require.Never(t, func() bool {
			select {
			case <-p.done:
				return true
			default:
				return p.statements.Load() != statements
			}
		}, 200*time.Millisecond, 10*time.Millisecond, what)
	}

	// The first typing answer also shows the typing subscription is live before room A is tried.
	first := startMatrixWakePoll(t, stack, "alice")
	for deadline := time.Now().Add(5 * time.Second); ; {
		require.True(t, time.Now().Before(deadline), "typing in the waiter's room answers it")
		typing(roomB, true)
		select {
		case <-first.done:
		case <-time.After(100 * time.Millisecond):
			continue
		}
		break
	}
	require.Equal(t, []string{stack.ids.User(writer)}, typists(first))
	require.EqualValues(t, 1, first.snapshots.Load(), "a typing-only wake reads no snapshot")

	poll := startMatrixWakePoll(t, stack, "alice")
	typing(roomA, true)
	waiting(poll, "typing in room A neither wakes nor reads for a waiter of room B")
	typing(roomB, true)
	waiting(poll, "an unchanged typist in room B reads no statement and keeps waiting")
	typing(roomB, false)
	select {
	case <-poll.done:
	case <-time.After(time.Second):
		t.Fatal("a typist leaving room B answers its waiter")
	}
	require.Empty(t, typists(poll))
	require.EqualValues(t, 1, poll.snapshots.Load(), "a typing-only wake reads no snapshot")
}

// Another member's private read marker is no change for a waiter: its room wake checks the waiter's rooms in one new
// snapshot, projects no room and keeps waiting. A message then answers it after projecting only its own room.
func TestMatrixSyncPrivateMarkerWakeReadsNoRoom(t *testing.T) {
	f := newProducerFixture(t)
	alice, aSubject := convOtherActor(t, f.pool, "marker-alice", "Marker Alice")
	writer, wSubject := convOtherActor(t, f.pool, "marker-writer", "Marker Writer")
	room := convRoom(t, f.pool, writer, alice, false)
	other := convRoom(t, f.pool, writer, alice, false)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = matrixWakeTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "MARKER-ALICE"},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "MARKER-WRITER"},
	})
	require.Eventually(t, func() bool {
		var n int
		err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&n)
		return err == nil && n == 1
	}, 5*time.Second, 10*time.Millisecond)
	text := []byte(`{"msgtype":"m.text","body":"marker witness"}`)
	event := stack.send(t, room, "marker-original", text, http.StatusOK)

	poll := startMatrixWakePoll(t, stack, "alice")
	marker := fmt.Appendf(nil, `{"m.fully_read":%q,"m.read.private":%q}`, event, event)
	stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(room))+"/read_markers",
		"uploader", "application/json", marker, http.StatusOK)
	require.Eventually(t, func() bool { return poll.snapshots.Load() == 2 }, time.Second, 10*time.Millisecond,
		"the marker's room wake checks the waiter's rooms")
	require.Never(t, func() bool {
		select {
		case <-poll.done:
			return true
		default:
			return false
		}
	}, 200*time.Millisecond, 10*time.Millisecond, "another member's private marker answers no waiter")
	require.EqualValues(t, 1, poll.projections.Load(), "the check projects no room")

	finish := time.Now()
	stack.send(t, other, "marker-message", text, http.StatusOK)
	poll.expectRoom(t, stack.ids.Room(other), finish)
	require.EqualValues(t, 2, poll.projections.Load(), "the message re-reads only its own room")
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
