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
	"time"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// MatrixGateway sends a Matrix pusher its notification (Matrix push gateway API, POST /_matrix/push/v1/notify) in the
// event_id_only format (#375): the event and room ids, the priority, the owner's counts (unread rooms, missed calls) and
// the pusher's app id, pushkey and data less its url. A pushkey the gateway rejects is gone, and the pusher is deleted.
type MatrixGateway struct {
	Client *http.Client
	Matrix matrixclient.MatrixIDs
}

func (g MatrixGateway) Send(ctx context.Context, _, _ string, keys json.RawMessage, message app.PushMessage) error {
	var pusher app.MatrixPusher
	if err := json.Unmarshal(keys, &pusher); err != nil {
		return fmt.Errorf("matrix pusher: %w", err)
	}
	if message.Room == nil || message.Event == nil || message.Counts == nil {
		return fmt.Errorf("matrix pusher notification: %w", domain.ErrInvalid)
	}
	if message.Expires != nil && time.Now().UnixMilli() >= *message.Expires {
		return app.ErrNotificationRingEnded // a ring that has stopped is not sent again
	}
	prio := "low" // a homeserver's priority: high for an event the owner's rules sound or highlight
	if message.High {
		prio = "high"
	}
	gateway, _ := pusher.Data["url"].(string)
	data := maps.Clone(pusher.Data)
	delete(data, "url")
	body, _ := json.Marshal(map[string]any{"notification": map[string]any{
		"event_id": matrixclient.Event(*message.Event), "room_id": g.Matrix.Room(*message.Room), "prio": prio,
		"counts": message.Counts, "devices": []map[string]any{{"app_id": pusher.AppID, "pushkey": pusher.PushKey, "data": data}},
	}})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("matrix push gateway: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := g.Client.Do(request)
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
	rejected, err := gatewayRejected(response.Body)
	if err != nil {
		return fmt.Errorf("matrix push gateway reply: %w: %w", app.ErrNotificationSendUnknown, err) // accepted, outcome unread
	}
	if slices.Contains(rejected, pusher.PushKey) {
		return app.ErrNotificationEndpointGone
	}
	return nil
}

// gatewayRejected is the pushkeys a gateway's reply rejects, read only from one whole reply object: anything else leaves
// the outcome unknown and every key in place.
func gatewayRejected(body io.Reader) ([]string, error) {
	var reply *struct {
		Rejected []string `json:"rejected"`
	}
	raw, err := io.ReadAll(body)
	if err == nil {
		err = json.Unmarshal(raw, &reply)
	}
	if err == nil && reply == nil {
		err = errors.New("no reply object")
	}
	if err != nil {
		return nil, err
	}
	return reply.Rejected, nil
}
