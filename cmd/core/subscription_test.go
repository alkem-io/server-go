package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type liveMessage struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// liveSocket is a graphql-transport-ws client over the forwarded-actor mount; its reader routes each subscription's
// messages to that id's channel, so one subscription's pushes never stand in for another's.
type liveSocket struct {
	conn   *websocket.Conn
	byID   map[string]chan liveMessage
	closed chan struct{}
	err    error
}

func forwardedActor(t *testing.T, actor uuid.UUID, expires time.Time) string {
	t.Helper()
	identity := map[string]any{"requester": actor, "effective": actor, "kratosId": uuid.New(), "session": map[string]any{"authenticated": true},
		"cookieSession": map[string]any{"expiresAt": expires, "absoluteExpiresAt": expires.Add(time.Hour)}}
	if actor == entity.AnonymousActorID {
		identity = map[string]any{"requester": actor, "effective": actor, "anonymous": true}
	}
	raw, err := json.Marshal(identity)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func dialLive(t *testing.T, server *httptest.Server, actor uuid.UUID, expires time.Time, ids ...string) *liveSocket {
	t.Helper()
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{middleware.ForwardedActorHeader: {forwardedActor(t, actor, expires)}}, Subprotocols: []string{"graphql-transport-ws"}})
	require.NoError(t, err)
	if response.Body != nil { // a 101 upgrade carries none
		require.NoError(t, response.Body.Close())
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	socket := &liveSocket{conn: conn, byID: map[string]chan liveMessage{}, closed: make(chan struct{})}
	for _, id := range append(ids, "") {
		socket.byID[id] = make(chan liveMessage, 128)
	}
	go func() {
		defer close(socket.closed)
		for {
			var message liveMessage
			if socket.err = wsjson.Read(context.WithoutCancel(t.Context()), conn, &message); socket.err != nil {
				return
			}
			if channel, ok := socket.byID[message.ID]; ok && (message.Type == "next" || message.Type == "error") {
				channel <- message
			}
		}
	}()
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "connection_init"}))
	return socket
}

// liveFollows reports each subscription's NATS follow: gqlgen opens every subscription in its own goroutine, so the test
// waits for the follows themselves rather than for time to pass.
type liveFollows struct {
	app.LiveEvents
	opened chan struct{}
}

func (l liveFollows) FollowSignal(ctx context.Context, topic string, key uuid.UUID) (<-chan json.RawMessage, error) {
	defer func() { l.opened <- struct{}{} }()
	return l.LiveEvents.FollowSignal(ctx, topic, key)
}

func (l liveFollows) FollowFact(ctx context.Context, kind string, aggregate uuid.UUID) (<-chan json.RawMessage, error) {
	defer func() { l.opened <- struct{}{} }()
	return l.LiveEvents.FollowFact(ctx, kind, aggregate)
}

func (l liveFollows) wait(t *testing.T, subscriptions int) {
	t.Helper()
	for range subscriptions {
		select {
		case <-l.opened:
		case <-time.After(15 * time.Second):
			t.Fatal("a subscription never followed its events")
		}
	}
}

func (s *liveSocket) subscribe(t *testing.T, id, query string, variables map[string]any) {
	t.Helper()
	require.NoError(t, wsjson.Write(t.Context(), s.conn, map[string]any{"id": id, "type": "subscribe",
		"payload": map[string]any{"query": query, "variables": variables}}))
}

func (s *liveSocket) next(t *testing.T, id string) liveMessage {
	t.Helper()
	select {
	case message := <-s.byID[id]:
		return message
	case <-time.After(15 * time.Second):
		t.Fatalf("subscription %s pushed nothing", id)
		return liveMessage{}
	}
}

func (s *liveSocket) quiet(t *testing.T, id string) {
	t.Helper()
	select {
	case message := <-s.byID[id]:
		t.Fatalf("subscription %s pushed %s", id, message.Payload)
	case <-time.After(3 * time.Second):
	}
}

func (s *liveSocket) closeStatus(t *testing.T) websocket.StatusCode {
	t.Helper()
	select {
	case <-s.closed:
		return websocket.CloseStatus(s.err)
	case <-time.After(15 * time.Second):
		t.Fatal("socket stayed open")
		return 0
	}
}

func pushedID(t *testing.T, message liveMessage, field string, subscriber uuid.UUID) uuid.UUID {
	t.Helper()
	require.Equal(t, "next", message.Type, string(message.Payload))
	var payload struct {
		Data       map[string]struct{ ID uuid.UUID }
		Errors     []any
		Extensions struct{ RequestContext struct{ Effective uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(message.Payload, &payload))
	require.Empty(t, payload.Errors)
	require.Equal(t, subscriber, payload.Extensions.RequestContext.Effective, "every push carries the socket's request context, as HTTP responses do")
	return payload.Data[field].ID
}

func TestCoreSubscriptionsPushTheSubscribersOwnRead(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	broker := testBroker(t, runtimeStartupNATS(t))
	f.store.SetLive(broker)
	follows := liveFollows{LiveEvents: broker, opened: make(chan struct{}, 128)}
	f.services.Live = follows
	serving, stopServing := context.WithCancel(t.Context())
	server := httptest.NewServer(middleware.ForwardedActor(endSocketsWith(serving, f.served)))
	t.Cleanup(server.Close)
	create := func(actor, parent uuid.UUID, blueprint map[string]any) uuid.UUID {
		t.Helper()
		var data struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, actor, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": parent, "blueprint": blueprint}}, &data))
		return data.CreatePost.Node.ID
	}
	call := func(actor uuid.UUID, document string, variables map[string]any) {
		t.Helper()
		var data map[string]any
		require.Empty(t, f.call(t, actor, document, variables, &data))
	}
	var data map[string]any
	require.NotEmpty(t, f.call(t, f.member, `subscription{notificationsUnreadCount}`, nil, &data), "POST serves no subscription")
	foreign, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://elsewhere.example"}, middleware.ForwardedActorHeader: {forwardedActor(t, f.member, time.Now().Add(time.Hour))}}})
	require.Error(t, err, "a foreign page cannot open the member's socket")
	require.Nil(t, foreign)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.NoError(t, response.Body.Close())
	require.Equal(t, websocket.StatusCode(4401), dialLive(t, server, entity.AnonymousActorID, time.Time{}).closeStatus(t))
	require.Equal(t, websocket.StatusNormalClosure, dialLive(t, server, f.member, time.Now().Add(time.Second)).closeStatus(t), "the socket ends at its session's expiry")

	choices := []any{map[string]any{"key": "options", "owner": "post", "type": "core.poll_option", "name": "default",
		"settings": map[string]any{"question": "When?", "allow_add": false}, "values": []any{
			map[string]any{"key": "one", "value": "First", "sort_order": 0, "settings": map[string]any{}},
			map[string]any{"key": "two", "value": "Second", "sort_order": 1, "settings": map[string]any{}}}}}
	poll := create(f.admin, f.space, postControlsBlueprint("poll", "Live poll", map[string]any{}, choices))
	callout, other := create(f.admin, f.space, postControlsBlueprint("text", "Live callout",
		map[string]any{"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true}}, nil)),
		create(f.admin, f.space, postControlsBlueprint("text", "Other callout",
			map[string]any{"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true}}, nil))
	var forum, category uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id,id FROM entity WHERE entity_type='forum_category' AND handle='help'`).Scan(&forum, &category))
	notices := []uuid.UUID{uuid.New(), uuid.New()}
	for _, id := range notices {
		_, err := f.pool.Exec(t.Context(), `INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at)
 SELECT $1,$2,1,id,now() FROM attribute_type WHERE namespace='core' AND name='mention'`, id, f.member)
		require.NoError(t, err)
	}
	var options []uuid.UUID
	rows, err := f.pool.Query(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id WHERE s.owner_entity_id=$1 ORDER BY c.sort_order`, poll)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		options = append(options, id)
	}
	require.NoError(t, rows.Err())

	system := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	require.NoError(t, serveWithOutbox(system, f.store, f.services.outbox, broker, zaptest.NewLogger(t), func(context.Context) error {
		outsider := dialLive(t, server, f.outsider, time.Now().Add(time.Hour), "activity", "changed")
		outsider.subscribe(t, "activity", `subscription($s:UUID!){activityCreated(scope:$s){id}}`, map[string]any{"s": f.space})
		outsider.subscribe(t, "changed", `subscription($p:UUID!){postChanged(post:$p){id}}`, map[string]any{"p": poll})
		for _, id := range []string{"activity", "changed"} {
			require.Contains(t, string(outsider.next(t, id).Payload), `"code":"FORBIDDEN"`, "a subscriber without READ is refused at subscribe")
		}
		capped := dialLive(t, server, f.member, time.Now().Add(time.Hour), "capped")
		for range 65 { // one over the socket's bound
			capped.subscribe(t, "capped", `subscription{notificationsUnreadCount}`, nil)
		}
		require.Contains(t, string(capped.next(t, "capped").Payload), `"code":"VALIDATION"`, "one socket holds a bounded number of subscriptions")
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, f.outsider)
		require.NoError(t, err) // now the platform administrator who edits and restores the member's discussion below
		member := dialLive(t, server, f.member, time.Now().Add(time.Hour), "changed", "responses", "deeper", "forum", "unread", "followed")
		admin := dialLive(t, server, f.admin, time.Now().Add(time.Hour), "activity", "changed")
		admin.subscribe(t, "activity", `subscription($s:UUID!){activityCreated(scope:$s){id subject{id}}}`, map[string]any{"s": f.space})
		member.subscribe(t, "changed", `subscription($p:UUID!){postChanged(post:$p){id}}`, map[string]any{"p": poll})
		member.subscribe(t, "responses", `subscription($p:UUID!){responseCreated(post:$p){id parentPost{id}}}`, map[string]any{"p": callout})
		member.subscribe(t, "deeper", `subscription($p:UUID!){responseCreated(post:$p){id}}`, map[string]any{"p": f.space})
		member.subscribe(t, "forum", `subscription($f:UUID!){forumDiscussionCreated(forum:$f){id}}`, map[string]any{"f": forum})
		member.subscribe(t, "followed", `subscription($s:UUID!){activityCreated(scope:$s){id subject{id}}}`, map[string]any{"s": f.space})
		member.subscribe(t, "unread", `subscription{notificationsUnreadCount}`, nil)
		admin.subscribe(t, "changed", `subscription($p:UUID!){postChanged(post:$p){id}}`, map[string]any{"p": poll})
		follows.wait(t, 64+6+2) // the capped socket's, the member's and the admin's subscriptions follow before the events below

		var subspace uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Live child','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 NULL,$3)`, f.space, "live-child-"+uuid.NewString(), f.admin).Scan(&subspace))
		postControlsStage(t, &documentFixture{pool: f.pool, space: subspace, admin: f.admin})
		published := create(f.admin, subspace, postControlsBlueprint("text", "Live news", map[string]any{}, nil))
		for { // the subspace's post reaches the parent space's feed
			var push struct {
				Data struct {
					ActivityCreated struct{ Subject struct{ ID uuid.UUID } }
				}
			}
			require.NoError(t, json.Unmarshal(admin.next(t, "activity").Payload, &push))
			if push.Data.ActivityCreated.Subject.ID == published {
				break
			}
		}
		create(f.member, other, postControlsBlueprint("text", "Answer elsewhere", map[string]any{}, nil)) // another post's response
		response := create(f.member, callout, postControlsBlueprint("text", "Live answer", map[string]any{}, nil))
		pushed := member.next(t, "responses")
		require.Equal(t, response, pushedID(t, pushed, "responseCreated", f.member))
		require.Contains(t, string(pushed.Payload), `"parentPost":{"id":"`+callout.String()+`"}`, "the client files a response under its parent")
		var read struct {
			Post struct{ ParentPost struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){post(id:$id){parentPost{id}}}`, map[string]any{"id": response}, &read))
		require.Equal(t, callout, read.Post.ParentPost.ID, "the plain post read answers its parent too")
		// the responses sit two levels below the space: the first push for its direct children is the post created after them
		direct := create(f.admin, f.space, postControlsBlueprint("text", "Live sibling", map[string]any{}, nil))
		require.Equal(t, direct, pushedID(t, member.next(t, "deeper"), "responseCreated", f.member))
		discussion := create(f.member, category, postControlsBlueprint("text", "Live topic "+uuid.NewString(), map[string]any{}, nil))
		require.Equal(t, discussion, pushedID(t, member.next(t, "forum"), "forumDiscussionCreated", f.member))
		call(f.outsider, `mutation($id:UUID!){updatePost(id:$id,about:{displayName:"Live topic, edited"}){node{id}}}`, map[string]any{"id": discussion})
		for _, event := range []string{"archive", "restore"} {
			call(f.outsider, `mutation($id:UUID!,$e:String!){setPostStatus(id:$id,event:$e){id}}`, map[string]any{"id": discussion, "e": event})
		}
		_, err = f.pool.Exec(t.Context(), `SELECT create_entity_with_profile('forum_category',$1,'live-category','Live',NULL,NULL,$2)`, forum, f.admin)
		require.NoError(t, err)
		// a new category, the posts above, an edit and a restore are no new discussion: the next push is the next discussion
		second := create(f.member, category, postControlsBlueprint("text", "Live topic "+uuid.NewString(), map[string]any{}, nil))
		require.Equal(t, second, pushedID(t, member.next(t, "forum"), "forumDiscussionCreated", f.member))
		call(f.member, `mutation($ids:[UUID!]){markNotifications(ids:$ids,state:READ){__typename}}`, map[string]any{"ids": notices[:1]})
		var unread struct {
			Data struct{ NotificationsUnreadCount int }
		}
		require.NoError(t, json.Unmarshal(member.next(t, "unread").Payload, &unread))
		require.Equal(t, 1, unread.Data.NotificationsUnreadCount, "marking one of two read pushes the remaining count")

		vote := `mutation($id:UUID!,$o:[UUID!]!){vote(post:$id,options:$o){id}}`
		call(f.admin, vote, map[string]any{"id": poll, "o": options[:1]})
		require.Equal(t, poll, pushedID(t, member.next(t, "changed"), "postChanged", f.member))
		require.Equal(t, poll, pushedID(t, admin.next(t, "changed"), "postChanged", f.admin))
		_, err = f.pool.Exec(t.Context(), `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.member, f.space)
		require.NoError(t, err)
		call(f.admin, vote, map[string]any{"id": poll, "o": options[1:]})
		require.Equal(t, poll, pushedID(t, admin.next(t, "changed"), "postChanged", f.admin))
		member.quiet(t, "changed") // revoked READ: the next event's read under the member pushes nothing
		// The response and space have separate READ grants while the followed post stays private.
		countOutsiderReads(t, f, response)
		countOutsiderReads(t, f, f.space)
		var retained struct{ Post *struct{ ID uuid.UUID } }
		const postByID = `query($id:UUID!){post(id:$id){id}}`
		require.Empty(t, f.call(t, f.member, postByID, map[string]any{"id": response}, &retained))
		require.NotNil(t, retained.Post)
		require.Equal(t, response, retained.Post.ID)
		require.Empty(t, f.call(t, f.member, postByID, map[string]any{"id": callout}, &retained))
		require.Nil(t, retained.Post)
		created, err := json.Marshal(app.LiveCreation{ID: response, Kind: "post", Depth: 1})
		require.NoError(t, err)
		broker.Signal(app.LiveCreated, callout, created)
		member.quiet(t, "responses")
		_, err = f.pool.Exec(t.Context(), `DELETE FROM grant_rule WHERE target_id=$1 AND id=(SELECT max(id) FROM grant_rule)`, f.space)
		require.NoError(t, err)
		member.next(t, "followed") // the followed scope did deliver, so the quiet check below proves a silence
		for len(member.byID["followed"]) > 0 {
			<-member.byID["followed"]
		}
		_, err = f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ',true FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='registered' AND c.condition IS NULL ORDER BY c.id LIMIT 1`, subspace)
		require.NoError(t, err)
		visibleChild := create(f.admin, subspace, postControlsBlueprint("text", "Live child after change", map[string]any{}, nil))
		var child struct{ Post struct{ ID uuid.UUID } }
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){post(id:$id){id}}`, map[string]any{"id": visibleChild}, &child))
		require.Equal(t, visibleChild, child.Post.ID)
		member.quiet(t, "followed")
		stopServing()
		require.Equal(t, websocket.StatusNormalClosure, admin.closeStatus(t), "serving's end closes the socket")
		return nil
	}))
}
