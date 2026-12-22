package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// A new access-change consumer starts at the facts published after it was created and rechecks every stored token once
// when it starts, which covers the tokens issued before it existed. A consumer that already exists keeps its own delivery
// policy, which JetStream cannot change, and keeps working.
func TestAccessConsumerSkipsHistoryAndRechecksEverythingOnStart(t *testing.T) {
	ctx, url := t.Context(), config.IntegrationNATSURL()
	const durable = "wopi-access-change"
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	broker, err := nats.Connect(ctx, url, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close(context.WithoutCancel(ctx)) })
	remove := func() { _ = js.DeleteConsumer(context.WithoutCancel(ctx), nats.StreamName, durable) }
	remove()
	t.Cleanup(remove)
	publish := func() domain.AccessScope {
		t.Helper()
		id := uuid.New()
		require.NoError(t, broker.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: nats.AccessChangedKind,
			AggregateID: id, Payload: []byte(`{"scope":"subtree"}`), CreatedAt: time.Now()}))
		return domain.AccessScope{Kind: "subtree", ID: id}
	}
	serve := func() (<-chan domain.AccessScope, func()) {
		served, cancel := context.WithCancel(ctx)
		scopes, done := make(chan domain.AccessScope, 1000), make(chan struct{})
		go func() {
			defer close(done)
			serveAccessChanges(served, url, zap.NewNop(), func(_ context.Context, scope domain.AccessScope) error {
				scopes <- scope
				return nil
			})
		}()
		return scopes, func() { cancel(); <-done }
	}
	until := func(scopes <-chan domain.AccessScope, want domain.AccessScope) (seen []domain.AccessScope) {
		t.Helper()
		timeout := time.After(15 * time.Second)
		for {
			select {
			case scope := <-scopes:
				if seen = append(seen, scope); scope == want {
					return seen
				}
			case <-timeout:
				t.Fatalf("no recheck of %v among %v", want, seen)
			}
		}
	}

	history := publish()
	scopes, stop := serve()
	seen := until(scopes, domain.AccessScope{Kind: "subtree", ID: entity.PlatformID})
	seen = append(seen, until(scopes, publish())...)
	stop()
	require.False(t, slices.Contains(seen, history), "a fact from before the consumer existed is not replayed")

	remove()
	_, err = js.CreateConsumer(ctx, nats.StreamName, jetstream.ConsumerConfig{Durable: durable, AckPolicy: jetstream.AckExplicitPolicy,
		FilterSubject: "alkemio." + nats.AccessChangedKind + ".*", DeliverPolicy: jetstream.DeliverLastPolicy}) // not a new one's policy
	require.NoError(t, err)
	pending := publish()
	scopes, stop = serve()
	defer stop()
	until(scopes, pending)
}

// A start recheck that fails, such as one made while Core is not up yet, is tried again by the same loop that registers the
// consumer, so the tokens issued before the consumer existed are checked once Core answers.
func TestAccessConsumerRetriesItsStartRecheckUntilItSucceeds(t *testing.T) {
	ctx, url := t.Context(), config.IntegrationNATSURL()
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	remove := func() { _ = js.DeleteConsumer(context.WithoutCancel(ctx), nats.StreamName, "wopi-access-change") }
	remove()
	t.Cleanup(remove)
	served, cancel := context.WithCancel(ctx)
	done, rechecked := make(chan struct{}), make(chan struct{})
	attempts := 0
	go func() {
		defer close(done)
		serveAccessChanges(served, url, zap.NewNop(), func(_ context.Context, scope domain.AccessScope) error {
			if scope.ID != entity.PlatformID {
				return nil
			}
			if attempts++; attempts == 1 {
				return errors.New("core is not up")
			}
			if attempts == 2 {
				close(rechecked)
			}
			return nil
		})
	}()
	select {
	case <-rechecked:
	case <-time.After(15 * time.Second):
		t.Fatal("the start recheck was not tried again")
	}
	cancel()
	<-done
}

// Closing the broker waits until the server has read what the client sent, the last acknowledgements included: the flush
// is a second PING on the wire, after the one that opened the connection.
func TestAccessConsumerFlushesItsBrokerOnClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	target, err := url.Parse(config.IntegrationNATSURL())
	require.NoError(t, err)
	relay, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = relay.Close() }()
	var sent bytes.Buffer
	relayed := make(chan error, 1)
	go func() {
		client, err := relay.Accept()
		if err != nil {
			relayed <- err
			return
		}
		server, err := net.Dial("tcp", target.Host)
		if err != nil {
			relayed <- err
			return
		}
		go func() { _, _ = io.Copy(client, server) }()
		_, err = io.Copy(io.MultiWriter(server, &sent), client)
		relayed <- errors.Join(err, server.Close(), client.Close())
	}()
	observed, logs := observer.New(zap.WarnLevel)
	serveAccessChanges(ctx, "nats://"+relay.Addr().String(), zap.New(observed), func(context.Context, domain.AccessScope) error {
		cancel()
		return nil
	})
	require.NoError(t, <-relayed)
	require.Equal(t, 2, bytes.Count(sent.Bytes(), []byte("PING\r\n")), "one round trip to connect and one to flush before the close")
	require.Empty(t, logs.FilterMessage("close NATS").All())
}
