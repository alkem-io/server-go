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
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

type APNs struct {
	Client   *http.Client
	Endpoint string
	Topic    string
	Tokens   *Tokens
	// App marks a configured push app (#264): it gets the structured payload under a generic alert. A VoIP app is a
	// PushKit topic that only calls reach; its push carries the call alone and expires with the ring (#265).
	App    bool
	VoIP   bool
	Matrix matrixclient.MatrixIDs
}

// APNsTokens is the signing token source of one Apple key, which every app signed with that key shares.
func APNsTokens(team, keyName string, keyPEM []byte) (*Tokens, error) {
	key, err := jwt.ParseECPrivateKeyFromPEM(keyPEM)
	if err != nil || key.Curve.Params().BitSize != 256 {
		return nil, fmt.Errorf("APNS_KEY_BASE64 must encode a P-256 private key")
	}
	return SharedTokens(oauth2.ReuseTokenSource(nil, apnsTokenSource{team: team, keyName: keyName, key: key})), nil
}

func (s APNs) Send(ctx context.Context, device, deliveryKey string, _ json.RawMessage, message app.PushMessage) error {
	token, err := ringToken(ctx, s.Tokens, message)
	if err != nil {
		return err
	}
	endpoint := s.Endpoint + "/3/device/" + url.PathEscape(device)
	headers := map[string]string{
		"apns-topic": s.Topic, "apns-push-type": "alert",
		"apns-id": uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey)).String(),
	}
	if message.Collapse { // the shown notification with the same id is replaced: one per chat room
		headers["apns-collapse-id"] = message.Tag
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
	client := nativePushClient{s.Client, "bearer"}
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

// Tokens is a provider's access token source shared by the senders of one credential (docs-review on 2a137fc). One
// fetch runs at a time, published for every send to join; only a live send starts one, and a send that stops waiting
// leaves nothing queued, so nothing is fetched for a send that gave up.
type Tokens struct {
	source oauth2.TokenSource
	fetch  atomic.Pointer[tokenFetch]
}

type tokenFetch struct {
	done  chan struct{}
	token *oauth2.Token
	err   error
}

func SharedTokens(source oauth2.TokenSource) *Tokens {
	return &Tokens{source: source}
}

// token joins the published fetch, or publishes and starts one, and waits for it until ctx ends.
func (t *Tokens) token(ctx context.Context) (*oauth2.Token, error) {
	fetch := t.fetch.Load()
	for fetch == nil && ctx.Err() == nil {
		mine := &tokenFetch{done: make(chan struct{})}
		if !t.fetch.CompareAndSwap(nil, mine) {
			fetch = t.fetch.Load()
			continue
		}
		fetch = mine
		go func() {
			mine.token, mine.err = t.source.Token()
			t.fetch.CompareAndSwap(mine, nil)
			close(mine.done)
		}()
	}
	if fetch == nil {
		return nil, fmt.Errorf("%w: provider token: %w", app.ErrNotificationSendUnknown, ctx.Err())
	}
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: provider token: %w", app.ErrNotificationSendUnknown, ctx.Err())
	case <-fetch.done:
		return fetch.token, fetch.err
	}
}

// ringToken is the provider's access token, fetched before the payload is built: a ring that stopped while the token
// was fetched is not sent, and an FCM ring's ttl counts from after the fetch (#265).
func ringToken(ctx context.Context, tokens *Tokens, message app.PushMessage) (*oauth2.Token, error) {
	token, err := tokens.token(ctx)
	if err == nil && message.Expires != nil && time.Now().UnixMilli() >= *message.Expires {
		return nil, app.ErrNotificationRingEnded
	}
	return token, err
}

type nativePushClient struct {
	client *http.Client
	scheme string
}

func (s nativePushClient) send(ctx context.Context, token *oauth2.Token, endpoint string, payload map[string]any, headers map[string]string, gone func(int, io.Reader) bool) error {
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
