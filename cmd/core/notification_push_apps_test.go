package main

import (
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
	token, pushType, topic, priority, expiration string
	body                                         map[string]any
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
	var abort atomic.Bool  // the next request ends without a response, its outcome unknown
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		time.Sleep(time.Duration(stall.Swap(0)) * time.Millisecond)
		if abort.Swap(false) {
			panic(http.ErrAbortHandler)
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
			request.Header.Get("apns-priority"), request.Header.Get("apns-expiration"), body})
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
	require.NoError(t, devices.MarkDeviceGrantRevoked(recipientCtx, grant)) // Matrix logout of PHONE
	var phoneRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM push_subscription WHERE endpoint='phone-token'`).Scan(&phoneRows))
	require.Zero(t, phoneRows, "the logout transaction deletes the device's registration")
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
	apnsSender := func(topic string, configured, voip bool) push.APNs {
		sender, err := push.NewAPNs(server.Client(), server.URL, topic, "team", "key", keyPEM)
		require.NoError(t, err)
		sender.App, sender.VoIP, sender.Matrix = configured, voip, ids
		return *sender
	}
	tokens := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token"})
	transports.senders["apns"] = apnsSender("net.alkemio.app", false, false).Send
	transports.apps = map[string]pushApp{
		alertApp: {send: apnsSender("io.alkem.messenger", true, false).Send},
		voipApp:  {send: apnsSender("io.alkem.messenger.voip", true, true).Send, voip: true},
		fcmApp: {send: (push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "fixture", Tokens: tokens, App: true,
			Matrix: ids}).Send, fcm: true},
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
		claimed, err := worker.DeliverNext(ctx)
		require.NoError(t, err)
		require.True(t, claimed)
	}

	deliver("user_conversation_message_direct", map[string]any{"title": "Ann", "body": "sent you a message", "url": "/?chat=" + room.String(),
		"tag": "messaging-digest-direct", "room": room})
	chat := take()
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
		"type": "message", "room_id": "!" + room.String() + ":alkemio.test", "purpose": "user_conversation_message_direct", "unread_count": badge}, messenger)
	assert.Equal(t, map[string]any{"token": "fcm-token", "android": map[string]any{"priority": "high"}, "data": map[string]any{
		"type": "message", "room_id": "!" + room.String() + ":alkemio.test", "purpose": "user_conversation_message_direct",
		"unread_count": fmt.Sprint(badge), "tag": "messaging-digest-direct"}}, chat["fcm-token"].body["message"], "FCM gets a data-only message")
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
	require.NoError(t, store.RecordNotificationPush(ctx, recipient, []app.NotificationPushFeedback{
		{ID: stale.ID, TransportID: stale.TransportID, Gone: true, Device: stale.Device}}))
	var rebound int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM push_subscription WHERE endpoint='rebound-token'`).Scan(&rebound))
	assert.Equal(t, 1, rebound, "the re-registered row survives the stale retirement")
	_, err = pool.Exec(ctx, `DELETE FROM push_subscription WHERE endpoint='rebound-token'`)
	require.NoError(t, err)
	assertNotificationDeliveryState(t, ctx, pool, "user_conversation_message_direct", "sent", "", 1)

	expires := time.Now().Add(30 * time.Second).UnixMilli()
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "caller_name": "Ann", "expires": expires})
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
		"caller": caller, "caller_name": "Ann", "expires": time.Now().Add(-time.Second).UnixMilli()})
	require.Empty(t, take(), "an ended ring reaches no registration")
	var state, outcome string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state,outcome FROM notification_delivery WHERE recipient_id=$1 AND purpose=$2
		ORDER BY outbox_id DESC LIMIT 1`, recipient, kind.ChatCallPurpose).Scan(&state, &outcome))
	assert.Equal(t, []string{"suppressed", "ring_ended"}, []string{state, outcome})
	// Each provider call checks the ring again: one that outlasts the ring leaves the next registration without it.
	stall.Store(3000)
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "caller_name": "Ann", "expires": time.Now().Add(2 * time.Second).UnixMilli()})
	assert.Len(t, take(), 1, "the registration after a provider call that outlasts the ring gets no ring")
	// When that first call's outcome is unknown, the ring may have arrived: the delivery stays sent_unknown, not ended.
	stall.Store(3000)
	abort.Store(true)
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "caller_name": "Ann", "expires": time.Now().Add(2 * time.Second).UnixMilli()})
	require.Empty(t, take())
	require.NoError(t, pool.QueryRow(ctx, `SELECT state,outcome FROM notification_delivery WHERE recipient_id=$1 AND purpose=$2
		ORDER BY outbox_id DESC LIMIT 1`, recipient, kind.ChatCallPurpose).Scan(&state, &outcome))
	assert.Equal(t, []string{"sent_unknown", "outcome_unknown"}, []string{state, outcome})

	// Each phone app takes the push types it declares (push_types, #455), messaging-app's values: with both apps on one
	// phone, the messenger on [message] and the Alkemio app on [activity], each push shows once; an app without a list
	// (here FCM) takes what it took before.
	for claimed := true; claimed; { // the unknown ring above is due again: it has ended, so it goes nowhere
		claimed, err = worker.DeliverNext(ctx)
		require.NoError(t, err)
	}
	require.Empty(t, take())
	transports.alkemio.types, err = pushTypes("the Alkemio app", []string{app.PushTypeActivity}, false, false)
	require.NoError(t, err)
	alert := transports.apps[alertApp]
	alert.types, err = pushTypes("push_apps "+alertApp, []string{app.PushTypeMessage}, false, false)
	require.NoError(t, err)
	transports.apps[alertApp] = alert
	worker.Send = transports.send
	chatPush := map[string]any{"title": "Ann", "body": "sent you a message", "url": "/?chat=" + room.String(), "room": room}
	deliver("user_conversation_message_direct", chatPush)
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
	deliver("user_conversation_message_direct", chatPush)
	require.ElementsMatch(t, []string{"default-token", "fcm-token"}, keys(take()), "with the messenger gone the Alkemio app takes the chat")
	// An Alkemio app registration on a platform with no Alkemio sender (an app-only APNs setup) covers nothing, so the
	// messenger takes the notice it could not send (CodeRabbit on bfce257).
	register("apns", "alert-token", &alertApp, nil)
	transports.senders["apns"] = nil
	deliver("space_communication_updates", notice)
	require.ElementsMatch(t, []string{"alert-token", "fcm-token"}, keys(take()), "with no Alkemio APNs sender the messenger takes the notice")
	// A call never falls back: an FCM app whose list leaves calls out gets no ring, though no other Android app takes one.
	fcm := transports.apps[fcmApp]
	fcm.types, err = pushTypes("push_apps "+fcmApp, []string{app.PushTypeMessage}, false, true)
	require.NoError(t, err)
	transports.apps[fcmApp] = fcm
	deliver(kind.ChatCallPurpose, map[string]any{"title": "", "body": "", "url": "/?chat=" + room.String(), "room": room, "event": event,
		"caller": caller, "caller_name": "Ann", "expires": time.Now().Add(30 * time.Second).UnixMilli()})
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
