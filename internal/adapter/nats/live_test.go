package nats_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// Close under a context without a deadline, as at shutdown, succeeds and still sends a signal published just before it.
func TestCloseWithoutDeadlineDeliversWhatWasPublished(t *testing.T) {
	t.Parallel()
	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url, "NATS_URL required")
	follower, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(follower.Close)
	key := uuid.New()
	signals, err := follower.SubscribeSync("live." + app.LiveInbox + "." + key.String())
	require.NoError(t, err)
	require.NoError(t, follower.Flush(), "the follower's interest is registered before the signal")
	sender, err := natsadapter.Connect(t.Context(), url, zap.NewNop())
	require.NoError(t, err)
	sender.Signal(app.LiveInbox, key, []byte(`"last words"`))
	require.NoError(t, sender.Close(context.WithoutCancel(t.Context())))
	signal, err := signals.NextMsg(5 * time.Second)
	require.NoError(t, err, "the signal published before Close arrives")
	require.JSONEq(t, `"last words"`, string(signal.Data))
}

// A closed connection loses the signal with a warning (it is loss-tolerant) and refuses a new follower.
func TestLiveOnAClosedConnection(t *testing.T) {
	t.Parallel()
	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url, "NATS_URL required")
	logs, observed := observer.New(zap.WarnLevel)
	client, err := natsadapter.Connect(t.Context(), url, zap.New(logs))
	require.NoError(t, err)
	closing, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Close(closing))
	client.Signal(app.LiveInbox, uuid.New(), nil)
	require.Equal(t, 1, observed.FilterMessage("live signal failed").Len())
	_, err = client.FollowSignal(t.Context(), app.LiveInbox, uuid.New())
	require.ErrorContains(t, err, "follow live.inbox.")
}
