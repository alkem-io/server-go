package push_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
)

var nativeMessage = json.RawMessage(`{"title":"New update","body":"Read the space updates","url":"https://example.test/space","eventType":"fixture"}`)

func TestAPNsSendsAlertAndPreservesProviderIdentity(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rawKey, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: rawKey})
	const deliveryKey = "42:post_published:recipient:push"
	for _, tc := range []struct {
		name   string
		status int
		reason string
		gone   bool
	}{
		{"accepted", http.StatusOK, "", false},
		{"accepted without body", http.StatusNoContent, "", false},
		{"acknowledgement lost", 0, "", false},
		{"bad device token", http.StatusBadRequest, "BadDeviceToken", true},
		{"gone", http.StatusGone, "Unregistered", true},
		{"token of another app", http.StatusBadRequest, "DeviceTokenNotForTopic", true}, // #265: no send to this topic can succeed
		{"other refusal", http.StatusBadRequest, "BadTopic", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, 2, request.ProtoMajor)
				assert.Equal(t, "/3/device/device-token", request.URL.Path)
				assert.Equal(t, "net.alkemio.app", request.Header.Get("apns-topic"))
				assert.Equal(t, "alert", request.Header.Get("apns-push-type"))
				assert.Equal(t, uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey)).String(), request.Header.Get("apns-id"))
				assert.Empty(t, request.Header.Get("apns-collapse-id"), "a tagged push that does not collapse names no collapse id")
				claims := &jwt.RegisteredClaims{}
				raw, _ := strings.CutPrefix(request.Header.Get("Authorization"), "bearer ")
				token, tokenErr := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"ES256"}))
				if assert.NoError(t, tokenErr) {
					assert.Equal(t, "key", token.Header["kid"])
					assert.Equal(t, "team", claims.Issuer)
					assert.NotNil(t, claims.IssuedAt)
				}
				body, readErr := io.ReadAll(request.Body)
				assert.NoError(t, readErr)
				assert.JSONEq(t, `{"aps":{"alert":{"title":"New update","body":"Read the space updates"}},"url":"https://example.test/space"}`, string(body))
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				response.WriteHeader(tc.status)
				if tc.reason != "" {
					_, _ = io.WriteString(response, `{"reason":"`+tc.reason+`"}`)
				}
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sender, err := newAPNs(server.Client(), server.URL, "net.alkemio.app", keyPEM)
			require.NoError(t, err)
			// A tagged notice that does not collapse, as a callout reaction is tagged.
			tagged := decoded(nativeMessage)
			tagged.Tag = "SPACE_COLLABORATION_CALLOUT_REACTION:post"
			err = sender.Send(t.Context(), "device-token", deliveryKey, nil, tagged)
			switch {
			case tc.status == 0:
				require.ErrorIs(t, err, app.ErrNotificationSendUnknown)
			case tc.gone:
				require.ErrorIs(t, err, app.ErrNotificationEndpointGone)
			case tc.status >= http.StatusOK && tc.status < http.StatusMultipleChoices:
				require.NoError(t, err)
			default:
				require.ErrorContains(t, err, "HTTP 400")
				require.NotErrorIs(t, err, app.ErrNotificationEndpointGone)
			}
		})
	}
}

func TestFCMSendsHTTPV1AlertAndKeepsBindingOnNotFound(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
	}{{"accepted", http.StatusOK}, {"wrong project", http.StatusNotFound}, {"acknowledgement lost", 0}} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/v1/projects/project/messages:send", request.URL.Path)
				assert.Equal(t, "Bearer access-token", request.Header.Get("Authorization"))
				body, err := io.ReadAll(request.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, `{"message":{"token":"device-token","notification":{"title":"New update","body":"Read the space updates"},"data":{"url":"https://example.test/space"}}}`, string(body))
				if test.status == 0 {
					panic(http.ErrAbortHandler)
				}
				response.WriteHeader(test.status)
			}))
			defer server.Close()
			sender := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "access-token"}))}
			err := sender.Send(t.Context(), "device-token", "", nil, decoded(nativeMessage))
			switch test.status {
			case 0:
				require.ErrorIs(t, err, app.ErrNotificationSendUnknown)
			case http.StatusOK:
				require.NoError(t, err)
			default:
				require.ErrorContains(t, err, "HTTP 404")
				require.NotErrorIs(t, err, app.ErrNotificationEndpointGone)
			}
		})
	}
}

// Android keeps one tray entry per tag; a chat push is tagged and collapsed by its room, so a room shows one entry that
// updates, and FCM keeps only the latest for an offline device.
func TestFCMCarriesReplaceTagToAndroid(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"message":{"token":"device-token","notification":{"title":"Team chat","body":"Ann sent a message"},"data":{"url":"https://example.test/?chat=room"},"android":{"notification":{"tag":"0b6a3c1e-5d2f-4c4e-9f0a-7d1b2c3d4e5f"},"collapse_key":"0b6a3c1e-5d2f-4c4e-9f0a-7d1b2c3d4e5f"}}}`, string(body))
	}))
	defer server.Close()
	sender := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "access-token"}))}
	event := json.RawMessage(`{"title":"Team chat","body":"Ann sent a message","url":"https://example.test/?chat=room","tag":"0b6a3c1e-5d2f-4c4e-9f0a-7d1b2c3d4e5f","collapse":true}`)
	require.NoError(t, sender.Send(t.Context(), "device-token", "", nil, decoded(event)))
}

func TestFCMRefusedTokenExchangeBeforeProviderDispatch(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/oauth", request.URL.Path)
		response.WriteHeader(http.StatusUnauthorized)
	}))
	defer tokenServer.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	private := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	account, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "fixture@example.test",
		"token_uri": tokenServer.URL + "/oauth", "private_key": string(private),
	})
	require.NoError(t, err)
	tokens, err := push.FCMServiceAccount(t.Context(), account)
	require.NoError(t, err)
	sender := push.FCM{Client: tokenServer.Client(), Endpoint: tokenServer.URL, Project: "fixture", Tokens: tokens}
	err = sender.Send(t.Context(), "device-token", "", nil, decoded(nativeMessage))
	require.ErrorContains(t, err, "401 Unauthorized")
	require.NotErrorIs(t, err, app.ErrNotificationSendUnknown)
}

func apnsKey(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	raw, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})
}

// A configured app (#264) gets the structured payload, event_id_only (messaging-app contract): a generic alert with sound,
// a notification-service wake and its room as thread, the Matrix ids of the room and message and the unread count, and
// never the rendered name, text or link.
func TestAPNsConfiguredAppCarriesRoomAndEvent(t *testing.T) {
	room, event := uuid.New(), uuid.New()
	keyPEM := apnsKey(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "io.alkem.messenger", request.Header.Get("apns-topic"))
		assert.Equal(t, "alert", request.Header.Get("apns-push-type"))
		assert.Equal(t, room.String(), request.Header.Get("apns-collapse-id"), "a chat push collapses by its room")
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"aps":{"alert":{"title":"Alkemio","body":"New message"},"badge":2,"sound":"default","mutable-content":1,
			"thread-id":"!`+room.String()+`:alkemio.test"},"type":"message","purpose":"mention","unread_count":2,
			"room_id":"!`+room.String()+`:alkemio.test","event_id":"$`+event.String()+`"}`, string(body))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	sender, err := newAPNs(server.Client(), server.URL, "io.alkem.messenger", keyPEM)
	require.NoError(t, err)
	sender.App, sender.Matrix = true, matrixclient.MatrixIDs{Server: "alkemio.test"}
	badge := int64(2)
	message, _ := json.Marshal(app.PushMessage{Title: "Ann", Body: "sent you a message", URL: "/?chat=" + room.String(),
		Tag: room.String(), Collapse: true, Badge: &badge, Room: &room, Event: &event, Purpose: "mention"})
	require.NoError(t, sender.Send(t.Context(), "device-token", "1:key", nil, decoded(message)))
}

// A PushKit topic carries the call alone, as an immediate VoIP push that expires with the ring (#265).
func TestAPNsVoIPAppSendsTheCall(t *testing.T) {
	room, event, caller := uuid.New(), uuid.New(), uuid.New()
	keyPEM := apnsKey(t)
	expires := time.Now().Add(time.Hour).Unix()*1000 + 500 // a ring still ringing, half a second past a whole second
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "io.alkem.messenger.voip", request.Header.Get("apns-topic"))
		assert.Equal(t, "voip", request.Header.Get("apns-push-type"))
		assert.Equal(t, "10", request.Header.Get("apns-priority"))
		assert.Equal(t, strconv.FormatInt(expires/1000+1, 10), request.Header.Get("apns-expiration"),
			"the ring's sender_ts plus lifetime, rounded up to the second")
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"purpose":"user_conversation_call","type":"call","room_id":"!`+room.String()+`:alkemio.test",
			"event_id":"$`+event.String()+`","sender_id":"@`+caller.String()+`:alkemio.test","has_video":"true"}`, string(body))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	sender, err := newAPNs(server.Client(), server.URL, "io.alkem.messenger.voip", keyPEM)
	require.NoError(t, err)
	sender.App, sender.VoIP, sender.Matrix = true, true, matrixclient.MatrixIDs{Server: "alkemio.test"}
	message, _ := json.Marshal(app.PushMessage{URL: "/?chat=" + room.String(), Room: &room, Event: &event, Caller: &caller,
		Purpose: "user_conversation_call", Video: true, Expires: &expires})
	require.NoError(t, sender.Send(t.Context(), "pushkit-token", "1:key", nil, decoded(message)))
}

// A configured FCM app gets data-only messages of the structured keys (messaging-app contract): a message and a call at
// high priority, other activity at normal priority, a ring living no longer than the ring (#264, #265).
func TestFCMConfiguredAppCarriesRoomAndRingsCalls(t *testing.T) {
	room, event, caller := uuid.New(), uuid.New(), uuid.New()
	var bodies []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		bodies = append(bodies, string(body))
	}))
	defer server.Close()
	sender := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", App: true,
		Matrix: matrixclient.MatrixIDs{Server: "alkemio.test"}, Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "access-token"}))}
	chat, _ := json.Marshal(app.PushMessage{Title: "Ann", Body: "sent you a message", URL: "/?chat=x", Tag: room.String(), Collapse: true,
		Room: &room, Event: &event, Purpose: "user_conversation_event"})
	expired := time.Now().Add(-time.Minute).UnixMilli()
	ring, _ := json.Marshal(app.PushMessage{URL: "/?chat=x", Room: &room, Event: &event, Caller: &caller,
		Purpose: "user_conversation_call", Expires: &expired})
	badge := int64(4)
	notice := uuid.New() // the inbox row the activity's notice created, which the app fetches by node(id)
	activity, _ := json.Marshal(app.PushMessage{Title: "Update in Space", Body: "Ann shared an update", URL: "/space/updates",
		Purpose: "space_communication_updates", Badge: &badge, Notification: &notice})
	live := time.Now().Add(time.Hour).UnixMilli()
	ringing, _ := json.Marshal(app.PushMessage{URL: "/?chat=x", Room: &room, Event: &event, Caller: &caller,
		Purpose: "user_conversation_call", Expires: &live})
	require.NoError(t, sender.Send(t.Context(), "device-token", "", nil, decoded(chat)))
	require.ErrorIs(t, sender.Send(t.Context(), "device-token", "", nil, decoded(ring)), app.ErrNotificationRingEnded, "an ended ring is not sent")
	require.NoError(t, sender.Send(t.Context(), "device-token", "", nil, decoded(ringing)))
	require.NoError(t, sender.Send(t.Context(), "device-token", "", nil, decoded(activity)))
	require.Len(t, bodies, 3)
	assert.JSONEq(t, `{"message":{"token":"device-token","android":{"priority":"high","collapse_key":"`+room.String()+`"},
		"data":{"type":"message","purpose":"user_conversation_event","room_id":"!`+room.String()+`:alkemio.test",
		"event_id":"$`+event.String()+`","tag":"`+room.String()+`"}}}`, bodies[0])
	var call struct {
		Message struct {
			Android map[string]string `json:"android"`
		} `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(bodies[1]), &call))
	assert.Regexp(t, `^(3599|3600|3601)s$`, call.Message.Android["ttl"], "a ring expires with the ring")
	assert.JSONEq(t, `{"message":{"token":"device-token","android":{"priority":"high","ttl":"`+call.Message.Android["ttl"]+`"},
		"data":{"purpose":"user_conversation_call","type":"call","room_id":"!`+room.String()+`:alkemio.test",
		"event_id":"$`+event.String()+`","sender_id":"@`+caller.String()+`:alkemio.test","has_video":"false"}}}`, bodies[1])
	assert.JSONEq(t, `{"message":{"token":"device-token","android":{"priority":"normal"},
		"data":{"type":"activity","purpose":"space_communication_updates","unread_count":"4","notification_id":"`+notice.String()+`"}}}`, bodies[2])
}

// slowTokens is a provider token source whose fetch takes the given time, as a credential refresh may.
type slowTokens time.Duration

func (d slowTokens) Token() (*oauth2.Token, error) {
	time.Sleep(time.Duration(d))
	return &oauth2.Token{AccessToken: "access-token"}, nil
}

// A ring is checked after the provider's token is fetched: one that stopped during the fetch is not sent, on FCM or APNs
// (CodeRabbit on #450).
func TestNativeRingEndedDuringTheTokenFetchIsNotSent(t *testing.T) {
	var sent int
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent++ }))
	defer server.Close()
	room, caller := uuid.New(), uuid.New()
	ring := func(left time.Duration) app.PushMessage {
		expires := time.Now().Add(left).UnixMilli()
		return app.PushMessage{Room: &room, Caller: &caller, Purpose: "user_conversation_call", Expires: &expires}
	}
	ids := matrixclient.MatrixIDs{Server: "alkemio.test"}
	fcm := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", App: true, Matrix: ids, Tokens: push.SharedTokens(slowTokens(200 * time.Millisecond))}
	apns := push.APNs{Client: server.Client(), Endpoint: server.URL, Topic: "app.voip", App: true, VoIP: true, Matrix: ids,
		Tokens: push.SharedTokens(slowTokens(200 * time.Millisecond))}
	for name, sender := range map[string]interface {
		Send(context.Context, string, string, json.RawMessage, app.PushMessage) error
	}{"fcm": fcm, "apns": apns} {
		require.ErrorIs(t, sender.Send(t.Context(), "device-token", "ring", nil, ring(50*time.Millisecond)), app.ErrNotificationRingEnded,
			"%s: the ring stopped while the token was fetched", name)
		require.NoError(t, sender.Send(t.Context(), "device-token", "ring", nil, ring(time.Minute)), "%s: a ring still ringing goes", name)
	}
	require.Equal(t, 2, sent, "only the rings still ringing reached the providers")
}

// heldTokens is a provider token refresh that does not return until the test ends.
type heldTokens chan struct{}

func (h heldTokens) Token() (*oauth2.Token, error) {
	<-h
	return &oauth2.Token{AccessToken: "access-token"}, nil
}

// Sends waiting for one shared token refresh end with their own call's deadline, as an unanswered call, and reach no
// provider (docs-review on 780442c).
func TestNativeTokenWaitEndsWithTheCallDeadline(t *testing.T) {
	var sent atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer server.Close()
	held := make(heldTokens)
	defer close(held)
	fcm := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", Tokens: push.SharedTokens(oauth2.ReuseTokenSource(nil, held))}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			call, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			results <- fcm.Send(call, "device-token", "delivery", nil, app.PushMessage{Title: "t", Body: "b", URL: "/"})
		}()
	}
	for range 2 {
		select {
		case err := <-results:
			require.ErrorIs(t, err, app.ErrNotificationSendUnknown)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(10 * time.Second):
			t.Fatal("a send still waits for the token refresh after its deadline")
		}
	}
	require.Zero(t, sent.Load())
}

// countedTokens is a provider refresh that counts its calls and ends when the test releases it.
type countedTokens struct {
	calls   *atomic.Int32
	release chan error
}

func (c countedTokens) Token() (*oauth2.Token, error) {
	c.calls.Add(1)
	if err := <-c.release; err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: "access-token"}, nil
}

// A send already cancelled starts no fetch, and a send that stopped waiting at its deadline leaves nothing queued: when
// the refresh it waited on fails, no other starts until a live send asks for one (docs-review and sanity on 2a137fc).
func TestNativeTokenWaitersThatGaveUpStartNoRefresh(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	var calls atomic.Int32
	release := make(chan error)
	defer close(release)
	fcm := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project",
		Tokens: push.SharedTokens(countedTokens{calls: &calls, release: release})}
	message := app.PushMessage{Title: "t", Body: "b", URL: "/"}
	cancelled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	require.ErrorIs(t, fcm.Send(cancelled, "device-token", "delivery", nil, message), app.ErrNotificationSendUnknown)
	require.Never(t, func() bool { return calls.Load() > 0 }, 100*time.Millisecond, 2*time.Millisecond,
		"a send already cancelled starts no fetch")
	live := make(chan error, 1)
	go func() { live <- fcm.Send(t.Context(), "device-token", "delivery", nil, message) }()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	call, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, fcm.Send(call, "device-token", "delivery", nil, message), app.ErrNotificationSendUnknown)
	release <- errors.New("refresh failed")
	require.ErrorContains(t, <-live, "refresh failed", "the live send takes the refresh's failure")
	require.Never(t, func() bool { return calls.Load() > 1 }, 200*time.Millisecond, 5*time.Millisecond,
		"the send that gave up starts no refresh")
}

// newAPNs is an APNs sender on its own host and topic, signed with the key's token source.
func newAPNs(client *http.Client, endpoint, topic string, keyPEM []byte) (*push.APNs, error) {
	tokens, err := push.APNsTokens("team", "key", keyPEM)
	return &push.APNs{Client: client, Endpoint: endpoint, Topic: topic, Tokens: tokens}, err
}

// decoded is a stored push payload as the transports hand it to a native sender, its purpose set as at the send.
func decoded(raw json.RawMessage) app.PushMessage {
	var message app.PushMessage
	_ = json.Unmarshal(raw, &message)
	var purpose struct {
		Purpose string `json:"purpose"`
	}
	_ = json.Unmarshal(raw, &purpose)
	message.Purpose = purpose.Purpose
	return message
}
