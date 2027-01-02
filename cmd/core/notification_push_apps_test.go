package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

type recordedPush struct {
	token, pushType, topic, priority, expiration, collapse string
	body                                                   map[string]any
}

// The messenger's registrations (#264, #265, #270): chat goes to the existing app unchanged and to the messenger with
// its room; a ring goes only to the voip and FCM-app registrations; a logged-out device's registration ends with it,
// and one that committed after its logout is retired unsent; an app no longer configured is kept and retried.
func TestNotificationPushAppsRingsAndDeviceRegistrations(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)

	var mu sync.Mutex
	var sent []recordedPush
	var stall atomic.Int64 // how long the next request takes, in ms
	var abort atomic.Bool  // the stalled request then ends without a response, its outcome unknown
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if delay := stall.Swap(0); delay > 0 {
			time.Sleep(time.Duration(delay) * time.Millisecond)
			if abort.Swap(false) {
				panic(http.ErrAbortHandler)
			}
		}
		raw, _ := io.ReadAll(request.Body)
		var body map[string]any
		assert.NoError(t, json.Unmarshal(raw, &body))
		token, _ := strings.CutPrefix(request.URL.Path, "/3/device/")
		if message, fcm := body["message"].(map[string]any); fcm {
			token = message["token"].(string)
		}
		mu.Lock()
		sent = append(sent, recordedPush{token, request.Header.Get("apns-push-type"), request.Header.Get("apns-topic"),
			request.Header.Get("apns-priority"), request.Header.Get("apns-expiration"), request.Header.Get("apns-collapse-id"), body})
		mu.Unlock()
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	take := func() map[string]recordedPush {
		mu.Lock()
		defer mu.Unlock()
		byToken := make(map[string]recordedPush, len(sent))
		for _, push := range sent {
			byToken[push.token] = push
		}
		sent = nil
		return byToken
	}

	devices := store.DeviceGrants()
	recipientCtx := app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient})
	grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "alkemio-messenger", ConsentRequestID: uuid.New()},
		RequesterID: recipient, EffectiveID: recipient, Subject: uuid.New(), DeviceID: "PHONE"}
	_, err = devices.ClaimDeviceGrant(recipientCtx, grant)
	require.NoError(t, err)
	require.NoError(t, devices.PromoteDeviceGrant(recipientCtx, grant))
	register := func(transport, token string, pushApp, device *string) {
		_, err := pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at,app,device_id)
		 SELECT $1,id,$2,'active',now(),$3,$4 FROM attribute_type WHERE namespace='push' AND name='transport.'||$5`,
			recipient, token, pushApp, device, transport)
		require.NoError(t, err)
	}
	alertApp, voipApp, fcmApp, removedApp, phone := "messenger.ios", "messenger.ios.voip", "messenger.android", "removed.app", "PHONE"
	register("apns", "default-token", nil, nil)
	register("apns", "alert-token", &alertApp, nil)
	register("apns", "voip-token", &voipApp, nil)
	register("fcm", "fcm-token", &fcmApp, nil)
	register("apns", "removed-app-token", &removedApp, nil)
	register("apns", "phone-token", &alertApp, &phone)
	pusherApp := "io.element.fixture"
	register("matrix", "phone-pusher", &pusherApp, &phone)
	require.NoError(t, devices.MarkDeviceGrantRevoked(recipientCtx, grant)) // Matrix logout of PHONE
	var phoneRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM push_subscription WHERE endpoint IN ('phone-token','phone-pusher')`).Scan(&phoneRows))
	require.Zero(t, phoneRows, "the logout transaction deletes the device's registration and its pusher")
	register("apns", "late-token", &alertApp, &phone) // a subscribePush that committed after the logout
	register("apns", "late-voip-token", &voipApp, &phone)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	transports, err := loadNotificationTransports(ctx, store, config.NotificationProviders{}, nil, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	ids := matrixclient.MatrixIDs{Server: "alkemio.test"}
	signing, err := push.APNsTokens("team", "key", keyPEM)
	require.NoError(t, err)
	apnsSender := func(topic string, configured, voip bool) push.APNs {
		return push.APNs{Client: server.Client(), Endpoint: server.URL, Topic: topic, Tokens: signing, App: configured, VoIP: voip, Matrix: ids}
	}
	tokens := push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token"}))
	transports.senders["apns"] = fixedSender(apnsSender("net.alkemio.app", false, false).Send)
	transports.apps = map[string]pushApp{
		alertApp: {send: fixedSender(apnsSender("io.alkem.messenger", true, false).Send)},
		voipApp:  {send: fixedSender(apnsSender("io.alkem.messenger.voip", true, true).Send), voip: true},
		fcmApp: {send: fixedSender((push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "fixture", Tokens: tokens, App: true,
			Matrix: ids}).Send), fcm: true},
	}
	worker := app.NotificationDeliveryWorker{Store: store, Send: transports.send, Policy: fixtureDeliveryPolicy}
	room, event, caller := uuid.New(), uuid.New(), uuid.New()
	deliver := func(purpose string, payload map[string]any) {
		var outboxID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
			recipient).Scan(&outboxID))
		raw, _ := json.Marshal(payload)
		_, err := pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
		 VALUES($1,$2,$3,'actor','push',$4)`, outboxID, purpose, recipient, raw)
		require.NoError(t, err)
		require.NoError(t, worker.Drain(ctx))
	}

	// A chat event's one push (the user, 2027-01-02: '"My recommendation: follow everyone else" yes'), tagged and collapsed by
	// its room, as the chat renderer stores it (the user, 2027-01-02: '"What's left on the server: just the collapse key per
	// room." sounds good!').
	deliver(kind.ChatPusherPurpose, map[string]any{"title": "Ann", "body": "sent you a message", "url": "/?chat=" + room.String(),
		"tag": room, "collapse": true, "room": room, "event": event, "high": true})
	chat := take()
	for _, token := range []string{"default-token", "alert-token"} {
		assert.Equal(t, room.String(), chat[token].collapse, "%s: an APNs chat push collapses by its room", token)
	}
	require.ElementsMatch(t, []string{"default-token", "alert-token", "fcm-token"}, keys(chat), "no chat push reaches PushKit")
	legacy := chat["default-token"]
	assert.Equal(t, "net.alkemio.app", legacy.topic)
	assert.Equal(t, map[string]any{"aps": map[string]any{"alert": map[string]any{"title": "Ann", "body": "sent you a message"},
		"badge": legacy.body["aps"].(map[string]any)["badge"]}, "url": "/?chat=" + room.String()}, legacy.body, "the existing app's push is unchanged")
	// The messenger's pushes are event_id_only (messaging-app contract): a generic alert, ids and the unread count, no
	// name, text or link; its extension fetches the rest through the Matrix API.
	messenger, badge := chat["alert-token"].body, legacy.body["aps"].(map[string]any)["badge"]
	assert.Equal(t, map[string]any{"aps": map[string]any{"alert": map[string]any{"title": "Alkemio", "body": "New message"}, "badge": badge,
		"sound": "default", "mutable-content": float64(1), "thread-id": "!" + room.String() + ":alkemio.test"},
		"type": "message", "room_id": "!" + room.String() + ":alkemio.test", "event_id": "$" + event.String(), "purpose": kind.ChatPusherPurpose,
		"unread_count": badge}, messenger)
	assert.Equal(t, map[string]any{"token": "fcm-token", "data": map[string]any{
		"type": "message", "room_id": "!" + room.String() + ":alkemio.test", "event_id": "$" + event.String(), "purpose": kind.ChatPusherPurpose,
		"unread_count": fmt.Sprint(badge), "tag": room.String()}, "android": map[string]any{"priority": "high", "collapse_key": room.String()}},
		chat["fcm-token"].body["message"], "FCM gets a data-only message, collapsed by its room")
	var late, removed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE endpoint IN ('late-token','late-voip-token')),
	 count(*) FILTER (WHERE endpoint='removed-app-token') FROM push_subscription WHERE user_id=$1`, recipient).Scan(&late, &removed))
	assert.Zero(t, late, "a registration of a logged-out device is retired unsent, a PushKit one by a chat push too")
	assert.Equal(t, 1, removed, "a registration whose app is no longer configured is kept")
	// A retirement removes the registration as the send read it: one re-registered on another session meanwhile stays.
	register("apns", "rebound-token", &alertApp, &phone)
	targets, err := store.NotificationPushTargets(ctx, recipient)
	require.NoError(t, err)
	stale := targets[slices.IndexFunc(targets, func(target app.NotificationPushTarget) bool { return target.Endpoint == "rebound-token" })]
	require.False(t, stale.Live)
	_, err = pool.Exec(ctx, `UPDATE push_subscription SET device_id=NULL WHERE endpoint='rebound-token'`) // a web session's subscribePush
	require.NoError(t, err)
	require.NoError(t, store.RecordNotificationPush(ctx, recipient, app.NotificationPushFeedback{
		ID: stale.ID, TransportID: stale.TransportID, Gone: true, Device: stale.Device, App: stale.App, Keys: stale.Keys}))
	var rebound int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM push_subscription WHERE endpoint='rebound-token'`).Scan(&rebound))
	assert.Equal(t, 1, rebound, "the re-registered row survives the stale retirement")
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE endpoint='rebound-token'`)
	require.NoError(t, err)
	assertNotificationDeliveryState(t, ctx, pool, kind.ChatPusherPurpose, "sent", "", 1)
	// An event a mention rule decided is labelled as the mention on the same one push, with the mention's purpose.
	deliver(kind.ChatPusherPurpose, map[string]any{"title": "You were mentioned", "body": "Ann mentioned you", "url": "/?chat=" + room.String(),
		"tag": room, "collapse": true, "room": room, "event": event, "high": true, "purpose": kind.ChatMentionPurpose})
	labelled := take()
	require.ElementsMatch(t, []string{"default-token", "alert-token", "fcm-token"}, keys(labelled), "one push to each registration")
	assert.Equal(t, kind.ChatMentionPurpose, labelled["alert-token"].body["purpose"])
	assert.Equal(t, kind.ChatMentionPurpose, labelled["fcm-token"].body["message"].(map[string]any)["data"].(map[string]any)["purpose"])

	expires := time.Now().Add(30 * time.Second).UnixMilli()
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "expires": expires})
	ring := take()
	require.ElementsMatch(t, []string{"voip-token", "fcm-token"}, keys(ring), "a ring reaches only call-capable registrations")
	assert.Equal(t, "voip", ring["voip-token"].pushType)
	assert.Equal(t, "10", ring["voip-token"].priority)
	assert.Equal(t, "io.alkem.messenger.voip", ring["voip-token"].topic)
	assert.Equal(t, strconv.FormatInt((expires+999)/1000, 10), ring["voip-token"].expiration, "a ring's push expires when the ring does")
	assert.Equal(t, map[string]any{"purpose": kind.ChatCallPurpose, "type": "call", "room_id": "!" + room.String() + ":alkemio.test",
		"event_id": "$" + event.String(), "sender_id": "@" + caller.String() + ":alkemio.test", "has_video": "false"},
		ring["voip-token"].body)
	fcmRing := ring["fcm-token"].body["message"].(map[string]any)
	android := fcmRing["android"].(map[string]any)
	assert.Equal(t, "high", android["priority"])
	ttl, err := time.ParseDuration(android["ttl"].(string))
	require.NoError(t, err)
	assert.InDelta(t, 30, ttl.Seconds(), 2, "the FCM ring lives as long as the ring")
	assert.NotContains(t, fcmRing, "notification")
	// A ring that has stopped ringing is not sent at all: a zero FCM ttl or a past APNs expiration still reaches a device
	// online now.
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "expires": time.Now().Add(-time.Second).UnixMilli()})
	require.Empty(t, take(), "an ended ring reaches no registration")
	var state, outcome string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state,outcome FROM notification_delivery WHERE recipient_id=$1 AND purpose=$2
		ORDER BY outbox_id DESC LIMIT 1`, recipient, kind.ChatCallPurpose).Scan(&state, &outcome))
	assert.Equal(t, []string{"suppressed", "ring_ended"}, []string{state, outcome})
	// Each registration is sent on its own: a provider call that stalls holds back no other registration.
	stall.Store(3000)
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "expires": time.Now().Add(2 * time.Second).UnixMilli()})
	assert.Len(t, take(), 2, "a stalled call holds back no other registration")
	// A call whose outcome is unknown is sent again, after checking the ring: one that ended meanwhile is not resent,
	// and the other registration's accepted push makes the delivery sent.
	stall.Store(3000)
	abort.Store(true)
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "expires": time.Now().Add(2 * time.Second).UnixMilli()})
	assert.Len(t, take(), 1, "the ended ring is not resent")
	require.NoError(t, pool.QueryRow(ctx, `SELECT state,COALESCE(outcome,'') FROM notification_delivery WHERE recipient_id=$1 AND purpose=$2
		ORDER BY outbox_id DESC LIMIT 1`, recipient, kind.ChatCallPurpose).Scan(&state, &outcome))
	assert.Equal(t, []string{"sent", ""}, []string{state, outcome})

	// Each phone app takes the push types it declares (push_types, #455), messaging-app's values: with both apps on one
	// phone, the messenger on [message] and the Alkemio app on [activity], each push shows once; an app without a list
	// (here FCM) takes what it took before.
	require.NoError(t, worker.Drain(ctx))
	require.Empty(t, take())
	transports.alkemio.types, err = pushTypes("the Alkemio app", []string{app.PushTypeActivity}, false, false)
	require.NoError(t, err)
	alert := transports.apps[alertApp]
	alert.types, err = pushTypes("push_apps "+alertApp, []string{app.PushTypeMessage}, false, false)
	require.NoError(t, err)
	transports.apps[alertApp] = alert
	worker.Send = transports.send
	chatPush := map[string]any{"title": "Ann", "body": "sent you a message", "url": "/?chat=" + room.String(), "tag": room, "collapse": true,
		"room": room, "event": event}
	deliver(kind.ChatPusherPurpose, chatPush)
	require.ElementsMatch(t, []string{"alert-token", "fcm-token"}, keys(take()), "a chat goes to the messenger, not the Alkemio app")
	notice := map[string]any{"title": "Update", "body": "A new update", "url": "/space"}
	deliver("space_communication_updates", notice)
	require.ElementsMatch(t, []string{"default-token", "fcm-token"}, keys(take()), "a notice goes to the Alkemio app, not the messenger")
	// Each app alone takes what no app on its platform lists (messaging-app, 2026-12-29): signed out of one app, the
	// person's other app on that platform takes its pushes. An app no longer configured takes nothing from anyone.
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE endpoint='default-token'`)
	require.NoError(t, err)
	deliver("space_communication_updates", notice)
	require.ElementsMatch(t, []string{"alert-token", "fcm-token"}, keys(take()), "with the Alkemio app gone the messenger takes the notice")
	register("apns", "default-token", nil, nil)
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE endpoint='alert-token'`)
	require.NoError(t, err)
	register("apns", "late-alert-token", &alertApp, &phone) // the logged-out phone's: retired unsent, it covers nothing
	deliver(kind.ChatPusherPurpose, chatPush)
	require.ElementsMatch(t, []string{"default-token", "fcm-token"}, keys(take()), "with the messenger gone the Alkemio app takes the chat")
	// An Alkemio app registration on a platform with no Alkemio sender (an app-only APNs setup) covers nothing, so the
	// messenger takes the notice it could not send (CodeRabbit on bfce257).
	register("apns", "alert-token", &alertApp, nil)
	transports.senders["apns"] = fixedSender(nil)
	deliver("space_communication_updates", notice)
	require.ElementsMatch(t, []string{"alert-token", "fcm-token"}, keys(take()), "with no Alkemio APNs sender the messenger takes the notice")
	// A call never falls back: an FCM app whose list leaves calls out gets no ring, though no other Android app takes one.
	fcm := transports.apps[fcmApp]
	fcm.types, err = pushTypes("push_apps "+fcmApp, []string{app.PushTypeMessage}, false, true)
	require.NoError(t, err)
	transports.apps[fcmApp] = fcm
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "expires": time.Now().Add(30 * time.Second).UnixMilli()})
	require.ElementsMatch(t, []string{"voip-token"}, keys(take()), "a ring reaches only the apps that list calls")
}

// push_types (#455): a type the app cannot take fails startup, before any sender is built: the Alkemio app and a
// non-voip APNs app ring nowhere, a voip app takes calls only, and an unknown type means nothing.
func TestPushTypesRefuseATypeTheAppCannotTake(t *testing.T) {
	for _, refused := range []config.NotificationProviders{
		{PushTypes: []string{app.PushTypeCall}},
		{PushTypes: []string{"chat"}},
		{Apps: map[string]config.PushApp{"voip": {Transport: "apns", VoIP: true, PushTypes: []string{app.PushTypeMessage}}}},
		{Apps: map[string]config.PushApp{"alert": {Transport: "apns", PushTypes: []string{app.PushTypeCall}}}},
	} {
		_, err := loadNotificationTransports(t.Context(), nil, refused, nil, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
		require.ErrorContains(t, err, "push_types cannot name", "%+v", refused)
	}
	types, err := pushTypes("push_apps android", []string{app.PushTypeMessage, app.PushTypeCall}, false, true)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{app.PushTypeMessage: true, app.PushTypeCall: true}, types, "an FCM app takes messages and calls")
	types, err = pushTypes("the Alkemio app", nil, false, false)
	require.NoError(t, err)
	require.Nil(t, types, "without a list an app takes what it took before")
}

func keys(pushes map[string]recordedPush) []string {
	out := make([]string, 0, len(pushes))
	for token := range pushes {
		out = append(out, token)
	}
	return out
}

// One Apple key signs every app it serves (#264): each app sends on its own host and topic, all with the key's one token.
func TestPushAppsShareOneAppleKeyEachOnItsOwnHostAndTopic(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	type call struct{ host, path, topic string }
	calls, tokens := make(chan call, 4), make(chan string, 4)
	host := func() *httptest.Server {
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			calls <- call{server.URL, r.URL.Path, r.Header.Get("apns-topic")}
			tokens <- r.Header.Get("Authorization")
		}))
		t.Cleanup(server.Close)
		return server
	}
	providers := config.NotificationProviders{Apps: map[string]config.PushApp{}}
	alkemio := host()
	providers.APNs.Endpoint, providers.APNs.Topic, providers.APNs.Team, providers.APNs.KeyID, providers.APNs.Key = alkemio.URL, "net.alkemio.app", "team", "key", keyPEM
	want := append(make([]call, 0, 4), call{alkemio.URL, "/3/device/alkemio-token", "net.alkemio.app"})
	for _, id := range []string{"messenger.ios", "messenger.ios.beta", "messenger.ios.dev"} {
		endpoint := host().URL
		providers.Apps[id] = config.PushApp{Transport: "apns", Topic: "io.alkem." + id, TeamID: "team", KeyID: "key", Key: keyPEM, Endpoint: endpoint}
		want = append(want, call{endpoint, "/3/device/" + id + "-token", "io.alkem." + id})
	}
	transports, err := loadNotificationTransports(t.Context(), nil, providers, nil, matrixclient.MatrixIDs{Server: "alkemio.test"}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	// No sender's client sets a deadline of its own: each call has the user's 30 seconds alone (TestPushCallHasThirtySeconds).
	require.Zero(t, transports.senders["apns"].client.Timeout)
	for id := range providers.Apps {
		require.Zero(t, transports.apps[id].send.client.Timeout, id)
	}
	room, event := uuid.New(), uuid.New()
	message := app.PushMessage{Title: "Ann", Body: "sent you a message", URL: "/", Room: &room, Event: &event, Purpose: kind.ChatPusherPurpose}
	client := alkemio.Client() // every test host serves the same certificate
	require.NoError(t, transports.senders["apns"].over(client)(t.Context(), "alkemio-token", "delivery", nil, message, nil))
	for id := range providers.Apps {
		require.NoError(t, transports.apps[id].send.over(client)(t.Context(), id+"-token", "delivery", nil, message, nil))
	}
	got, signed := make([]call, 0, 4), map[string]bool{}
	for range 4 {
		got, signed[<-tokens] = append(got, <-calls), true
	}
	require.ElementsMatch(t, want, got, "each app on its own host and topic")
	require.Len(t, signed, 1, "every app of the key sends the key's one token")
}

// Each provider call has the user's 30 seconds, no less (the user's decision of 2026-12-30: "30 seconds per attempt, 3
// resends, then give up.").
func TestPushCallHasThirtySeconds(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	left := make(chan time.Duration, 1)
	transports := notificationTransports{store: store, blocksEmail: emptyTestEmailBlacklist, senders: testSenders(map[string]any{
		"apns": func(ctx context.Context, _, _ string, _ json.RawMessage, _ app.PushMessage) error {
			deadline, _ := ctx.Deadline()
			left <- time.Until(deadline)
			return nil
		}})}
	_, err := pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
	 SELECT $1,id,'thirty-token','active',now() FROM attribute_type WHERE namespace='push' AND name='transport.apns'`, recipient)
	require.NoError(t, err)
	row := app.NotificationDelivery{Recipient: &recipient, DestinationKey: recipient.String(), Purpose: "space_communication_updates",
		Channel: "push", Payload: json.RawMessage(`{"title":"Update","body":"One push","url":"/"}`)}
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
		recipient).Scan(&row.OutboxID))
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
	 VALUES($1,$2,$3,'actor','push',$4)`, row.OutboxID, row.Purpose, recipient, row.Payload)
	require.NoError(t, err)
	require.NoError(t, transports.send(ctx, row))
	require.InDelta(t, float64(30*time.Second), float64(<-left), float64(2*time.Second), "the call's deadline is 30 seconds away")
}

// A call whose outcome is unknown is sent again over a fresh connection, 4 calls in all, after which the push is given up
// for good, as unknown (dead_letter, outcome_unknown) apart from one that definitely failed (exhausted); a registration
// that took it is not sent it again (the user's limit of 2026-12-30). An endpoint's calls are kept in the claimed row as
// they are made: a failure leaves the rest to later claims, 4 calls in all, and a call reserved but never answered, as
// when a pod stops mid-call, is spent and unknown.
func TestPushResendsOverFreshConnectionsThenGivesUp(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	var mu sync.Mutex
	calls, connections := map[string]int{}, map[string]map[string]bool{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.URL.Path, "/3/device/")
		mu.Lock()
		calls[token]++
		call := calls[token]
		if connections[token] == nil {
			connections[token] = map[string]bool{}
		}
		connections[token][r.RemoteAddr] = true
		mu.Unlock()
		switch {
		case token == "late-failure-token" && call == 4 || strings.HasPrefix(token, "failing-"):
			w.WriteHeader(http.StatusServiceUnavailable)
		case token == "stuck-token" || token == "late-failure-token":
			panic(http.ErrAbortHandler) // the stream ends without a reply: the outcome is unknown
		}
	}))
	server.EnableHTTP2 = true // one connection carries every call unless each resend opens its own
	server.StartTLS()
	t.Cleanup(server.Close)
	sender := push.APNs{Endpoint: server.URL, Topic: "net.alkemio.app", Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token"}))}
	transports := notificationTransports{store: store, blocksEmail: emptyTestEmailBlacklist, senders: map[string]pushSender{
		"apns": {server.Client(), func(client *http.Client) pushSend { a := sender; a.Client = client; return native(a.Send) }}}}
	worker := app.NotificationDeliveryWorker{Store: store, Send: transports.send, Policy: fixtureDeliveryPolicy}
	register := func(token string) {
		_, err := pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
		 SELECT $1,id,$2,'active',now() FROM attribute_type WHERE namespace='push' AND name='transport.apns'`, recipient, token)
		require.NoError(t, err)
	}
	deliver := func(purpose string) {
		var outboxID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
			recipient).Scan(&outboxID))
		_, err := pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
		 VALUES($1,$2,$3,'actor','push','{"title":"Update","body":"One push","url":"/"}')`, outboxID, purpose, recipient)
		require.NoError(t, err)
		require.NoError(t, worker.Drain(ctx))
	}
	register("stuck-token")
	deliver("given_up_alone")
	require.Equal(t, 4, calls["stuck-token"], "a call of unknown outcome and its 3 resends")
	require.Len(t, connections["stuck-token"], 4, "each resend on a connection of its own")
	assertNotificationDeliveryState(t, ctx, pool, "given_up_alone", "dead_letter", "outcome_unknown", 1)
	register("accepting-token")
	deliver("taken_beside")
	require.Equal(t, 8, calls["stuck-token"])
	require.Equal(t, 1, calls["accepting-token"], "the registration that took it is not sent it again")
	assertNotificationDeliveryState(t, ctx, pool, "taken_beside", "sent", "", 1)
	require.NoError(t, worker.Drain(ctx))
	require.Equal(t, map[string]int{"stuck-token": 8, "accepting-token": 1}, calls, "a push given up or taken is not sent again")

	_, err := pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1`, recipient)
	require.NoError(t, err)
	register("late-failure-token")
	deliver("fails_on_last_call")
	require.NoError(t, worker.Drain(ctx))
	require.Equal(t, 4, calls["late-failure-token"], "a failure on the last resend is given up too, never claimed for a fifth call")
	assertNotificationDeliveryState(t, ctx, pool, "fails_on_last_call", "dead_letter", "outcome_unknown", 1)

	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1`, recipient)
	require.NoError(t, err)
	register("failing-token")
	deliver("fails_each_claim")
	require.Equal(t, 4, calls["failing-token"], "each claim makes the next of the endpoint's 4 calls, never 4 more")
	assertNotificationDeliveryState(t, ctx, pool, "fails_each_claim", "dead_letter", "exhausted", 4)

	// A pod stopped after reserving the endpoint's first call: the next claim counts it spent and its answer unknown.
	var outboxID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
		recipient).Scan(&outboxID))
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,state,attempts,destination)
	 SELECT $1,'interrupted',$2,'actor','push','{"title":"Update","body":"One push","url":"/"}','sent_unknown',1,jsonb_build_object(p.id::text,'{"calls":1,"answered":0}'::jsonb)
	 FROM push_subscription p WHERE p.user_id=$2`, outboxID, recipient)
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	require.Equal(t, 7, calls["failing-token"], "the reserved call is spent: 3 calls are left")
	assertNotificationDeliveryState(t, ctx, pool, "interrupted", "dead_letter", "outcome_unknown", 4)

	// An unknown call outlives what follows it: its registration removed since, beside one that uses up its calls; and
	// beside a registration that fails every claim (one with no configured sender), up to the last claim.
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1`, recipient)
	require.NoError(t, err)
	register("failing-beside-token")
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
		recipient).Scan(&outboxID))
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,destination)
	 VALUES($1,'unsubscribed_unknown',$2,'actor','push','{"title":"Update","body":"One push","url":"/"}',jsonb_build_object($3::text,'{"calls":1,"answered":0}'::jsonb))`,
		outboxID, recipient, uuid.New())
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	require.Equal(t, 4, calls["failing-beside-token"])
	assertNotificationDeliveryState(t, ctx, pool, "unsubscribed_unknown", "dead_letter", "outcome_unknown", 4)
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1`, recipient)
	require.NoError(t, err)
	register("stuck-token")
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
	 SELECT $1,id,'unsent-token','active',now() FROM attribute_type WHERE namespace='push' AND name='transport.fcm'`, recipient)
	require.NoError(t, err)
	deliver("unknown_beside_failures")
	require.Equal(t, 12, calls["stuck-token"])
	assertNotificationDeliveryState(t, ctx, pool, "unknown_beside_failures", "dead_letter", "outcome_unknown", 5)
	// A push a registration removed since had accepted is delivered, though no registration is left to send to.
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1`, recipient)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`,
		recipient).Scan(&outboxID))
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,state,attempts,destination)
	 VALUES($1,'accepted_before_removal',$2,'actor','push','{"title":"Update","body":"One push","url":"/"}','sent_unknown',1,
	 jsonb_build_object($3::text,'{"calls":1,"answered":1,"outcome":"accepted"}'::jsonb))`, outboxID, recipient, uuid.New())
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	assertNotificationDeliveryState(t, ctx, pool, "accepted_before_removal", "sent", "", 2)
}

// A read receipt's counts-only push to a Matrix pusher is sent as such (outcome counts_only), so no app badge counts it;
// an event's push is an ordinary sent push (D1, #450).
func TestCountsOnlyPushIsNoBadgedAlert(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	for purpose, payload := range map[string]string{"counts": `{"title":"","body":"","url":""}`,
		"event": fmt.Sprintf(`{"title":"","body":"","url":"","room":%q,"event":%q}`, uuid.New(), uuid.New())} {
		var outboxID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,jsonb_build_object('p',$2::text)) RETURNING id`,
			recipient, purpose).Scan(&outboxID))
		_, err := pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
		 VALUES($1,$2,$3,'actor','push',$4)`, outboxID, kind.ChatPusherPurpose, recipient, payload)
		require.NoError(t, err)
	}
	worker := app.NotificationDeliveryWorker{Store: store, Policy: fixtureDeliveryPolicy,
		Send: func(context.Context, app.NotificationDelivery) error { return nil }}
	require.NoError(t, worker.Drain(ctx))
	outcomes := textPairs(t, ctx, pool, `SELECT o.payload->>'p',d.state||' '||COALESCE(d.outcome,'') FROM notification_delivery d
	 JOIN outbox o ON o.id=d.outbox_id WHERE d.recipient_id=$1`, recipient)
	require.Equal(t, map[string]string{"counts": "sent counts_only", "event": "sent "}, outcomes)
}
