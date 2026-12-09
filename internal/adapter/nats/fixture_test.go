package nats_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func bindTestKinds(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *postgres.Store, capability, class string, kinds ...string) postgres.RegistryData {
	t.Helper()
	mirror := testkit.DeclareOutbox(t, ctx, pool, capability, class, false, kinds...)
	registry, err := postgres.LoadRegistry(ctx, pgscope.New(pool), mirror, consumers.Core(ctx, t, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())))
	require.NoError(t, err)
	store.SetRegistry(registry)
	return registry
}

func infrastructure(t *testing.T) (context.Context, *pgxpool.Pool, *adapter.Client, jetstream.JetStream) {
	t.Helper()
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	require.NotEmpty(t, config.IntegrationNATSURL(), "NATS_URL required")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool := testkit.RegistryDatabase(t)
	coreActor, err := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()).ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, coreActor)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: coreActor, Effective: coreActor})
	// Isolated databases share a broker; their physical delivery IDs must not collide.
	_, err = pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, uuid.NewString())
	require.NoError(t, err)
	client, err := adapter.Connect(ctx, config.IntegrationNATSURL(), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(ctx)) })
	conn, err := natsgo.Connect(config.IntegrationNATSURL())
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	return ctx, pool, client, js
}
