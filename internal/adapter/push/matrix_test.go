package push_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
)

// A gateway's push counts as sent once its reply is read whole: a reply cut short leaves the outcome unknown, not sent,
// and a reply rejecting the pusher's key retires it.
func TestMatrixGatewayReplyDecidesTheOutcome(t *testing.T) {
	var reply atomic.Value
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(reply.Load().(string)))
	}))
	defer gateway.Close()
	pusher, err := json.Marshal(app.MatrixPusher{AppID: "io.element.fixture", PushKey: "PUSHKEY", Kind: "http",
		Data: map[string]any{"url": gateway.URL + app.MatrixPushGatewayPath, "format": app.MatrixPushEventIDOnly}})
	require.NoError(t, err)
	room, event := uuid.New(), uuid.New()
	message := app.PushMessage{Room: &room, Event: &event, Counts: &app.MatrixPushCounts{Unread: 1}}
	sender := push.MatrixGateway{Client: gateway.Client(), Matrix: matrixclient.MatrixIDs{Server: "alkemio.test"}}

	reply.Store(`{"rejected":[]}`)
	require.NoError(t, sender.Send(t.Context(), "", "", pusher, message))
	reply.Store(`{"rejected":["PUSH`)
	require.ErrorIs(t, sender.Send(t.Context(), "", "", pusher, message), app.ErrNotificationSendUnknown)
	reply.Store(`{"rejected":["PUSHKEY"]}`)
	require.ErrorIs(t, sender.Send(t.Context(), "", "", pusher, message), app.ErrNotificationEndpointGone)
}
