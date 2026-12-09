package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/app"
)

type APNs struct {
	Client   *http.Client
	Endpoint string
	Topic    string
	Tokens   oauth2.TokenSource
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
	endpoint := s.Endpoint + "/3/device/" + url.PathEscape(device)
	alert := map[string]string{"title": message.Title, "body": message.Body}
	aps := map[string]any{"alert": alert}
	if message.Badge != nil {
		aps["badge"] = *message.Badge
	}
	payload := map[string]any{"aps": aps, "url": message.URL}
	headers := map[string]string{
		"apns-topic": s.Topic, "apns-push-type": "alert",
		"apns-id": uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey)).String(),
	}
	client := nativePushClient{s.Client, s.Tokens, "bearer", 5 * time.Second}
	return client.send(ctx, endpoint, payload, headers, apnsEndpointGone)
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
	return json.NewDecoder(io.LimitReader(body, 4096)).Decode(&refusal) == nil && refusal.Reason == "BadDeviceToken"
}

type nativePushClient struct {
	client  *http.Client
	tokens  oauth2.TokenSource
	scheme  string
	timeout time.Duration
}

func (s nativePushClient) send(ctx context.Context, endpoint string, payload map[string]any, headers map[string]string, gone func(int, io.Reader) bool) error {
	token, err := s.tokens.Token()
	if err != nil {
		return err
	}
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
