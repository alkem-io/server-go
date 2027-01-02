package push

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

const fcmScope = "https://www.googleapis.com/auth/firebase.messaging"
const fcmRequestTimeout = 10 * time.Second

type FCM struct {
	Client   *http.Client
	Endpoint string
	Project  string
	Tokens   *Tokens
	// App marks a configured push app (#264): it gets a data-only message of the structured keys, at high priority for
	// a message or a ringing call, which expires with the ring (#265).
	App    bool
	Matrix matrixclient.MatrixIDs
}

func FCMServiceAccount(ctx context.Context, credentials []byte) (*Tokens, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: fcmRequestTimeout})
	account, err := google.CredentialsFromJSONWithType(ctx, credentials, google.ServiceAccount, fcmScope)
	if err != nil {
		return nil, fmt.Errorf("FCM service account: %w", err)
	}
	return SharedTokens(account.TokenSource), nil
}

func (s FCM) Send(ctx context.Context, device, _ string, _ json.RawMessage, message app.PushMessage) error {
	token, err := ringToken(ctx, s.Tokens, message)
	if err != nil {
		return err
	}
	fcmMessage := map[string]any{
		"token": device, "notification": map[string]string{"title": message.Title, "body": message.Body},
		"data": map[string]string{"url": message.URL},
	}
	// Android replaces the tray entry that carries the same tag; an untagged push stacks. A collapsing push's tag is its
	// collapse key too, so FCM keeps only the latest of them for a device that is offline.
	android := map[string]any{}
	if message.Tag != "" {
		android["notification"] = map[string]string{"tag": message.Tag}
	}
	if message.Collapse {
		android["collapse_key"] = message.Tag
	}
	if len(android) > 0 {
		fcmMessage["android"] = android
	}
	if s.App { // data-only, so the app's messaging service always runs and fetches what it shows
		data, android := structured(s.Matrix, message), map[string]any{"priority": "normal"}
		if message.Collapse {
			android["collapse_key"] = message.Tag
		}
		if message.Badge != nil {
			data["unread_count"] = strconv.FormatInt(*message.Badge, 10)
		}
		if message.Tag != "" {
			data["tag"] = message.Tag
		}
		if data["type"] != "activity" { // a message or a ring is not delayed by Doze
			android["priority"] = "high"
		}
		if message.Expires != nil {
			android["ttl"] = strconv.FormatInt(max(0, expiresAt(*message.Expires)-time.Now().Unix()), 10) + "s"
		}
		fcmMessage = map[string]any{"token": device, "data": data, "android": android}
	}
	payload := map[string]any{"message": fcmMessage}
	endpoint := s.Endpoint + "/v1/projects/" + url.PathEscape(s.Project) + "/messages:send"
	client := nativePushClient{s.Client, "Bearer"}
	return client.send(ctx, token, endpoint, payload, nil, nil)
}
