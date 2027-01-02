package push_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
)

// A gateway's push counts as sent once its reply is read whole, with rejected an array of strings as the push gateway
// API requires: any other reply leaves the outcome unknown, not sent, and retires no key; an empty array rejects none,
// and a reply rejecting the pusher's key retires it. A reply is read up to 64 KiB, the user's bound of 2027-01-02: one
// byte more leaves the outcome unknown and the key in place.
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
	for _, unread := range []string{`{"rejected":["PUSH`, `null`, `{"rejected":["PUSHKEY"]}garbage`, `{}`, `{"rejected":null}`,
		`{"rejected":["PUSHKEY",null]}`, `{"rejected":"PUSHKEY"}`, `{"REJECTED":["PUSHKEY"]}`} {
		reply.Store(unread)
		err := sender.Send(t.Context(), "", "", pusher, message)
		require.ErrorIs(t, err, app.ErrNotificationSendUnknown, "%s is no reply object", unread)
		require.NotErrorIs(t, err, app.ErrNotificationEndpointGone)
	}
	reply.Store(`{"rejected":["PUSHKEY"]}`)
	require.ErrorIs(t, sender.Send(t.Context(), "", "", pusher, message), app.ErrNotificationEndpointGone)
	atBound := `{"rejected":["PUSHKEY"]}` + strings.Repeat(" ", 64<<10-len(`{"rejected":["PUSHKEY"]}`))
	reply.Store(atBound)
	require.ErrorIs(t, sender.Send(t.Context(), "", "", pusher, message), app.ErrNotificationEndpointGone, "64 KiB is read whole")
	reply.Store(atBound + " ")
	err = sender.Send(t.Context(), "", "", pusher, message)
	require.ErrorIs(t, err, app.ErrNotificationSendUnknown, "a longer reply is not read")
	require.NotErrorIs(t, err, app.ErrNotificationEndpointGone)
}
