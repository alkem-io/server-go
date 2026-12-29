package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// matrixGatewayReplyBytes bounds how much of a gateway's reply is read for its rejected pushkeys; a longer reply is
// read as rejecting none, so it never stops a delivery.
const matrixGatewayReplyBytes = 1 << 20

// MatrixGateway sends a Matrix pusher its notification (Matrix push gateway API, POST /_matrix/push/v1/notify) in the
// event_id_only format (#375): the event and room ids, the priority, the owner's counts (unread rooms, missed calls) and
// the pusher's app id, pushkey and data less its url. A pushkey the gateway rejects is gone, and the pusher is deleted.
type MatrixGateway struct {
	Client *http.Client
	Matrix matrixclient.MatrixIDs
}

func (g MatrixGateway) Send(ctx context.Context, _, _ string, keys, content json.RawMessage) error {
	var pusher app.MatrixPusher
	if err := json.Unmarshal(keys, &pusher); err != nil {
		return fmt.Errorf("matrix pusher: %w", err)
	}
	var message app.PushMessage
	if err := json.Unmarshal(content, &message); err != nil || message.Room == nil || message.Event == nil || message.Counts == nil {
		return fmt.Errorf("matrix pusher notification: %w", domain.ErrInvalid)
	}
	gateway, _ := pusher.Data["url"].(string)
	data := maps.Clone(pusher.Data)
	delete(data, "url")
	body, _ := json.Marshal(map[string]any{"notification": map[string]any{
		"event_id": matrixclient.Event(*message.Event), "room_id": g.Matrix.Room(*message.Room), "prio": message.Priority,
		"counts": message.Counts, "devices": []map[string]any{{"app_id": pusher.AppID, "pushkey": pusher.PushKey, "data": data}},
	}})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("matrix push gateway: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := noRedirects(g.Client).Do(request)
	if errors.Is(err, publicnet.ErrNotPublic) {
		return fmt.Errorf("matrix push gateway: %w", err) // refused before anything was sent: a failed send
	}
	if err != nil {
		return fmt.Errorf("matrix push gateway: %w: %w", app.ErrNotificationSendUnknown, err)
	}
	defer func() { _ = response.Body.Close() }()
	if err := pushResponse("matrix push gateway", response.StatusCode, false); err != nil {
		return err
	}
	var reply struct {
		Rejected []string `json:"rejected"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, matrixGatewayReplyBytes)).Decode(&reply); err != nil {
		return fmt.Errorf("matrix push gateway reply: %w: %w", app.ErrNotificationSendUnknown, err) // accepted, outcome unread
	}
	if slices.Contains(reply.Rejected, pusher.PushKey) {
		return app.ErrNotificationEndpointGone
	}
	return nil
}
