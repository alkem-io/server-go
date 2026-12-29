package push_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
)

// A Web Push endpoint and a Matrix push gateway are addresses a person chose: a redirect from either is a failed send,
// never followed past the address's checks (the user's consent under S15, 2026-12-29, #450).
func TestPersonChosenEndpointsFollowNoRedirect(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()
	redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL+app.MatrixPushGatewayPath)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	pusher, err := json.Marshal(app.MatrixPusher{AppID: "io.element.fixture", PushKey: "PUSHKEY", Kind: "http",
		Data: map[string]any{"url": redirector.URL + app.MatrixPushGatewayPath, "format": app.MatrixPushEventIDOnly}})
	require.NoError(t, err)
	room, event := uuid.New(), uuid.New()
	message, err := json.Marshal(app.PushMessage{Room: &room, Event: &event, Counts: &app.MatrixPushCounts{Unread: 1}})
	require.NoError(t, err)
	gateway := push.MatrixGateway{Client: redirector.Client(), Matrix: matrixclient.MatrixIDs{Server: "alkemio.test"}}
	require.Error(t, gateway.Send(t.Context(), "", "", pusher, message), "a gateway's redirect is a failed send")

	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	keys, err := json.Marshal(app.WebPushKeys{Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		P256DH: base64.RawURLEncoding.EncodeToString(receiver.PublicKey().Bytes())})
	require.NoError(t, err)
	sender := push.WebPush{Client: redirector.Client(), Subscriber: "push@example.test", PublicKey: publicKey, PrivateKey: privateKey}
	require.Error(t, sender.Send(t.Context(), redirector.URL+"/subscription", "", keys, json.RawMessage(`{"title":"t"}`)),
		"a Web Push endpoint's redirect is a failed send")

	require.Zero(t, followed.Load(), "no redirect is followed")
}
