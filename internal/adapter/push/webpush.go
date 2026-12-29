package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/app"
)

type WebPush struct {
	Client     *http.Client
	Subscriber string
	PublicKey  string
	PrivateKey string
}

func (s WebPush) Send(ctx context.Context, endpoint, _ string, storedKeys, payload json.RawMessage) error {
	var keys app.WebPushKeys
	_ = json.Unmarshal(storedKeys, &keys)
	subscription := &webpush.Subscription{Endpoint: endpoint, Keys: webpush.Keys{Auth: keys.Auth, P256dh: keys.P256DH}}
	const ttl = 4 * 7 * 24 * 60 * 60
	options := &webpush.Options{
		Subscriber: s.Subscriber, VAPIDPublicKey: s.PublicKey, VAPIDPrivateKey: s.PrivateKey, TTL: ttl, HTTPClient: noRedirects(s.Client),
	}
	response, err := webpush.SendNotificationWithContext(ctx, payload, subscription, options)
	if err != nil {
		if errors.Is(err, publicnet.ErrNotPublic) {
			return fmt.Errorf("web push request: %w", err) // refused before anything was sent: a failed send
		}
		var network *url.Error
		if errors.As(err, &network) {
			return fmt.Errorf("web push request: %w", app.ErrNotificationSendUnknown)
		}
		return fmt.Errorf("prepare Web Push request: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	return pushResponse("web push", response.StatusCode, response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone)
}
