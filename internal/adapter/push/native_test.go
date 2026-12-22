package push_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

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
		{"wrong topic", http.StatusBadRequest, "DeviceTokenNotForTopic", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, 2, request.ProtoMajor)
				assert.Equal(t, "/3/device/device-token", request.URL.Path)
				assert.Equal(t, "net.alkemio.app", request.Header.Get("apns-topic"))
				assert.Equal(t, "alert", request.Header.Get("apns-push-type"))
				assert.Equal(t, uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey)).String(), request.Header.Get("apns-id"))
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
			sender, err := push.NewAPNs(server.Client(), server.URL, "net.alkemio.app", "team", "key", keyPEM)
			require.NoError(t, err)
			err = sender.Send(t.Context(), "device-token", deliveryKey, nil, nativeMessage)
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
			sender := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "access-token"})}
			err := sender.Send(t.Context(), "device-token", "", nil, nativeMessage)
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
	err = sender.Send(t.Context(), "device-token", "", nil, nativeMessage)
	require.ErrorContains(t, err, "401 Unauthorized")
	require.NotErrorIs(t, err, app.ErrNotificationSendUnknown)
}

// On Android a tagged push takes the place of the one with the same tag still in the tray. Without the tag every chat
// digest stays beside the earlier ones (client-web#10935).
func TestFCMCarriesThePushTag(t *testing.T) {
	const tagged = `{"title":"Design team","body":"2 new messages","url":"/?chat=room","tag":"messaging-digest-group"}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"message":{"token":"device-token","notification":{"title":"Design team","body":"2 new messages"},
			"data":{"url":"/?chat=room"},"android":{"notification":{"tag":"messaging-digest-group"}}}}`, string(body))
	}))
	defer server.Close()
	sender := push.FCM{Client: server.Client(), Endpoint: server.URL, Project: "project", Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "access-token"})}
	require.NoError(t, sender.Send(t.Context(), "device-token", "", nil, json.RawMessage(tagged)))
}
