package push

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
	Tokens   oauth2.TokenSource
	// App marks a configured push app (#264): its data carries the structured keys, and a ringing call goes as a
	// high-priority data message that wakes the app to ring (#265).
	App    bool
	Matrix matrixclient.MatrixIDs
}

func FCMServiceAccount(ctx context.Context, credentials []byte) (oauth2.TokenSource, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: fcmRequestTimeout})
	account, err := google.CredentialsFromJSONWithType(ctx, credentials, google.ServiceAccount, fcmScope)
	if err != nil {
		return nil, fmt.Errorf("FCM service account: %w", err)
	}
	return account.TokenSource, nil
}

func (s FCM) Send(ctx context.Context, device, _ string, _, content json.RawMessage) error {
	var message app.PushMessage
	_ = json.Unmarshal(content, &message)
	fcmMessage := map[string]any{
		"token": device, "notification": map[string]string{"title": message.Title, "body": message.Body},
		"data": map[string]string{"url": message.URL},
	}
	// Android replaces the tray entry that carries the same tag; an untagged push stacks.
	if message.Tag != "" {
		fcmMessage["android"] = map[string]any{"notification": map[string]string{"tag": message.Tag}}
	}
	if s.App {
		data := structured(s.Matrix, message)
		data["url"] = message.URL
		fcmMessage["data"] = data
		if message.Caller != nil {
			delete(fcmMessage, "notification")
			fcmMessage["android"] = map[string]any{"priority": "high"}
		}
	}
	payload := map[string]any{"message": fcmMessage}
	endpoint := s.Endpoint + "/v1/projects/" + url.PathEscape(s.Project) + "/messages:send"
	client := nativePushClient{s.Client, s.Tokens, "Bearer", fcmRequestTimeout}
	return client.send(ctx, endpoint, payload, nil, nil)
}
