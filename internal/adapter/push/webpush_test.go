package push_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
)

func TestWebPushSendsEncryptedPayloadAndClassifiesResponse(t *testing.T) {
	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	auth := make([]byte, 16)
	_, err = rand.Read(auth)
	require.NoError(t, err)
	keys, err := json.Marshal(app.WebPushKeys{Auth: base64.RawURLEncoding.EncodeToString(auth), P256DH: base64.RawURLEncoding.EncodeToString(receiver.PublicKey().Bytes())})
	require.NoError(t, err)
	const message = `{"title":"A new update","body":"Read the space updates"}`
	for _, tc := range []struct {
		name   string
		status int
		gone   bool
	}{
		{"queued", http.StatusCreated, false},
		{"acknowledgement lost", 0, false},
		{"missing", http.StatusNotFound, true},
		{"expired", http.StatusGone, true},
		{"throttled", http.StatusTooManyRequests, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/subscription", request.URL.Path)
				assert.Equal(t, "aes128gcm", request.Header.Get("Content-Encoding"))
				assert.Equal(t, "2419200", request.Header.Get("TTL"))
				assert.Regexp(t, `^vapid t=[^,]+, k=`, request.Header.Get("Authorization"))
				body, readErr := io.ReadAll(request.Body)
				assert.NoError(t, readErr)
				assert.NotEmpty(t, body)
				assert.NotContains(t, string(body), message)
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				response.WriteHeader(tc.status)
			}))
			defer server.Close()
			sender := push.WebPush{Client: server.Client(), Subscriber: "push@example.test", PublicKey: publicKey, PrivateKey: privateKey}
			err := sender.Send(t.Context(), server.URL+"/subscription", "", keys, json.RawMessage(message))
			switch {
			case tc.status == 0:
				require.ErrorIs(t, err, app.ErrNotificationSendUnknown)
			case tc.gone:
				require.ErrorIs(t, err, app.ErrNotificationEndpointGone)
			case tc.status == http.StatusCreated:
				require.NoError(t, err)
			default:
				require.ErrorContains(t, err, "HTTP 429")
				require.NotErrorIs(t, err, app.ErrNotificationEndpointGone)
			}
		})
	}
}

func TestWebPushRejectsUnusableSubscriptionBeforeSending(t *testing.T) {
	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	sender := push.WebPush{Client: http.DefaultClient, Subscriber: "push@example.test", PublicKey: publicKey, PrivateKey: privateKey}
	err = sender.Send(t.Context(), "https://push.example.test/subscription", "", json.RawMessage(`{"auth":"!","p256dh":"!"}`),
		json.RawMessage(`{"title":"Test"}`))
	require.ErrorContains(t, err, "prepare Web Push request")
	require.NotErrorIs(t, err, app.ErrNotificationSendUnknown)
}
