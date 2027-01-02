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
	"time"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// MatrixGateway sends a Matrix pusher its notification (Matrix push gateway API, POST /_matrix/push/v1/notify) in the
// event_id_only format (#375): the event and room ids, the priority, the owner's counts (unread rooms, missed calls) and
// the pusher's app id, pushkey and data less its url. After the owner's read receipt moves it sends the counts alone. A pushkey the gateway rejects is gone, and the pusher is deleted.
type MatrixGateway struct {
	Client *http.Client
	Matrix matrixclient.MatrixIDs
}

func (g MatrixGateway) Send(ctx context.Context, _, _ string, keys json.RawMessage, message app.PushMessage) error {
	var pusher app.MatrixPusher
	if err := json.Unmarshal(keys, &pusher); err != nil {
		return fmt.Errorf("matrix pusher: %w", err)
	}
	if message.Counts == nil || (message.Room == nil) != (message.Event == nil) {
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
	notification := map[string]any{"counts": message.Counts,
		"devices": []map[string]any{{"app_id": pusher.AppID, "pushkey": pusher.PushKey, "data": data}}}
	if message.Event != nil { // else a read receipt's counts only, as a homeserver sends them after a read
		notification["event_id"], notification["room_id"], notification["prio"] = matrixclient.Event(*message.Event), g.Matrix.Room(*message.Room), prio
	}
	body, _ := json.Marshal(map[string]any{"notification": notification})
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
	rejected, err := gatewayRejects(response.Body, pusher.PushKey)
	if err != nil {
		return fmt.Errorf("matrix push gateway reply: %w: %w", app.ErrNotificationSendUnknown, err) // accepted, outcome unread
	}
	if rejected {
		return app.ErrNotificationEndpointGone
	}
	return nil
}

// gatewayReplyLimit bounds how much of a gateway's reply is read: the gateway is a person's, so its reply is outside
// input. The user's decision of 2027-01-02 (S15 consent), verbatim: "(b)", answering "should Core limit how much of a
// push gateway's reply it reads? (b) 64 KiB, the same as Hydra".
const gatewayReplyLimit = 64 << 10

// gatewayRejects is whether a gateway's reply rejects the pushkey. Only one whole reply object whose "rejected", by that
// exact key, is an array of strings is read, as the push gateway API requires of a 200; anything else, or a reply longer
// than gatewayReplyLimit, leaves the outcome unknown and the key in place. An empty array rejects nothing.
func gatewayRejects(body io.Reader, pushKey string) (bool, error) {
	var reply map[string]json.RawMessage
	var keys []any
	raw, err := io.ReadAll(io.LimitReader(body, gatewayReplyLimit+1))
	if err == nil && len(raw) > gatewayReplyLimit {
		err = errors.New("reply longer than 64 KiB")
	}
	if err == nil {
		err = json.Unmarshal(raw, &reply)
	}
	if err == nil {
		err = json.Unmarshal(reply["rejected"], &keys)
	}
	if err == nil && keys == nil {
		err = errors.New("no rejected array")
	}
	rejects := false
	for _, key := range keys {
		value, isString := key.(string)
		if !isString && err == nil {
			err = errors.New("a rejected pushkey is not a string")
		}
		rejects = rejects || value == pushKey
	}
	return rejects && err == nil, err
}
