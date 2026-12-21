package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The imported group admin sweep is a temporary repair: when it fails, Core logs it and starts.
func TestCoreStartsWhenTheImportedGroupSweepFails(t *testing.T) {
	// Serial: starts its own service containers.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	cfg := &config.Config{CapabilityConsumerBackoff: []time.Duration{30 * time.Second}}
	cfg.Bootstrap.DefaultFlowStates = []string{"Backlog", "Done"}
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	configureCoreNotificationFixture(t, cfg, "")
	core, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(core)
	services, err := buildSpacesServices(ctx, pool, store, cfg, logger)
	require.NoError(t, err)
	require.NoError(t, services.bootstrap(ctx, store, cfg, logger))

	// The sweep reads first messages; the rest of the start does not.
	_, err = pool.Exec(ctx, `ALTER TABLE message RENAME TO message_unavailable`)
	require.NoError(t, err)
	require.NoError(t, services.bootstrap(ctx, store, cfg, logger))
	require.Len(t, logs.FilterMessage("imported group admin sweep failed").All(), 1)
}
