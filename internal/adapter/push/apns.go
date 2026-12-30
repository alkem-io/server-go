package push

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/app"
)

type APNs struct {
	Client   *http.Client
	Endpoint string
	Topic    string
	Tokens   oauth2.TokenSource
	// App marks a configured push app (#264): it gets the structured payload under a generic alert. A VoIP app is a
	// PushKit topic that only calls reach; its push carries the call alone and expires with the ring (#265).
	App    bool
	VoIP   bool
	Matrix matrixclient.MatrixIDs
}

func NewAPNs(client *http.Client, endpoint, topic, team, keyName string, keyPEM []byte) (*APNs, error) {
	key, err := jwt.ParseECPrivateKeyFromPEM(keyPEM)
	if err != nil || key.Curve.Params().BitSize != 256 {
		return nil, fmt.Errorf("APNS_KEY_BASE64 must encode a P-256 private key")
	}
	tokens := oauth2.ReuseTokenSource(nil, apnsTokenSource{team: team, keyName: keyName, key: key})
	return &APNs{Client: client, Endpoint: endpoint, Topic: topic, Tokens: tokens}, nil
}

func (s APNs) Send(ctx context.Context, device, deliveryKey string, _, content json.RawMessage) error {
	var message app.PushMessage
	_ = json.Unmarshal(content, &message)
	token, err := ringToken(s.Tokens, message)
	if err != nil {
		return err
	}
	endpoint := s.Endpoint + "/3/device/" + url.PathEscape(device)
	headers := map[string]string{
		"apns-topic": s.Topic, "apns-push-type": "alert",
		"apns-id": uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey)).String(),
	}
	payload := map[string]any{}
	if s.App {
		for key, value := range structured(s.Matrix, message) {
			payload[key] = value
		}
	}
	switch {
	case s.VoIP:
		headers["apns-push-type"], headers["apns-priority"] = "voip", "10"
		if message.Expires != nil {
			headers["apns-expiration"] = strconv.FormatInt(expiresAt(*message.Expires), 10)
		}
	case s.App: // a generic alert the app's notification service extension replaces with what it fetches
		body := "New activity"
		if payload["type"] == "message" {
			body = "New message"
		}
		aps := map[string]any{"alert": map[string]string{"title": "Alkemio", "body": body}, "sound": "default", "mutable-content": 1,
			"thread-id": cmp.Or(message.Tag, message.Purpose)}
		if room, ok := payload["room_id"].(string); ok {
			aps["thread-id"] = room
		}
		if message.Badge != nil {
			aps["badge"], payload["unread_count"] = *message.Badge, *message.Badge
		}
		payload["aps"] = aps
	default:
		aps := map[string]any{"alert": map[string]string{"title": message.Title, "body": message.Body}}
		if message.Badge != nil {
			aps["badge"] = *message.Badge
		}
		payload["aps"], payload["url"] = aps, message.URL
	}
	client := nativePushClient{s.Client, "bearer", 5 * time.Second}
	return client.send(ctx, token, endpoint, payload, headers, apnsEndpointGone)
}

func apnsEndpointGone(status int, body io.Reader) bool {
	if status == http.StatusGone {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	var refusal struct {
		Reason string `json:"reason"`
	}
	// DeviceTokenNotForTopic: the token belongs to another app, and no send to this topic can succeed (#265).
	return json.NewDecoder(io.LimitReader(body, 4096)).Decode(&refusal) == nil &&
		(refusal.Reason == "BadDeviceToken" || refusal.Reason == "DeviceTokenNotForTopic")
}

// ringToken is the provider's access token, fetched before the payload is built: a ring that stopped while the token
// was fetched is not sent, and an FCM ring's ttl counts from after the fetch (#265).
func ringToken(tokens oauth2.TokenSource, message app.PushMessage) (*oauth2.Token, error) {
	token, err := tokens.Token()
	if err == nil && message.Expires != nil && time.Now().UnixMilli() >= *message.Expires {
		return nil, app.ErrNotificationRingEnded
	}
	return token, err
}

type nativePushClient struct {
	client  *http.Client
	scheme  string
	timeout time.Duration
}

func (s nativePushClient) send(ctx context.Context, token *oauth2.Token, endpoint string, payload map[string]any, headers map[string]string, gone func(int, io.Reader) bool) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	body, _ := json.Marshal(payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", s.scheme+" "+token.AccessToken)
	request.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %w", app.ErrNotificationSendUnknown, err)
	}
	defer func() { _ = response.Body.Close() }()
	return pushResponse("native push", response.StatusCode, gone != nil && gone(response.StatusCode, response.Body))
}

// noRedirects is the client calling an address a person chose (a Web Push endpoint, a Matrix push gateway): it follows no
// redirect, which would carry the call past the address's checks (the user's consent under S15, 2026-12-29, #450). A
// redirect is a failed send.
func noRedirects(client *http.Client) *http.Client {
	refusing := *client
	refusing.CheckRedirect = publicnet.RefuseRedirect
	return &refusing
}

func pushResponse(provider string, status int, endpointGone bool) error {
	if endpointGone {
		return app.ErrNotificationEndpointGone
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return fmt.Errorf("%s provider returned HTTP %d", provider, status)
	}
	return nil
}

type apnsTokenSource struct {
	team    string
	keyName string
	key     *ecdsa.PrivateKey
}

func (s apnsTokenSource) Token() (*oauth2.Token, error) {
	issued := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{Issuer: s.team, IssuedAt: jwt.NewNumericDate(issued)})
	token.Header["kid"] = s.keyName
	value, err := token.SignedString(s.key)
	if err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: value, TokenType: "bearer", Expiry: issued.Add(time.Hour)}, nil
}
