package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestStartupResolvesOnlyDeclaredActiveCoreServiceActor(t *testing.T) {
	// Serial: sets the environment for the test.
	cfg := &config.Config{}
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	for _, tc := range []struct {
		name string
		sql  []string
	}{
		{"declared", nil},
		{"inactive", []string{`UPDATE agent SET status='disabled' WHERE id=(SELECT id FROM entity WHERE handle='core')`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			ctx := context.Background()
			var declared uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE handle='core'`).Scan(&declared))
			serviceIdentityFixture(ctx, t, pool, tc.sql...)
			services, err := buildSpacesServices(ctx, pool, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), cfg, zap.NewNop())
			if tc.sql == nil {
				require.NoError(t, err)
				require.Equal(t, declared, services.CoreServiceActor)
				require.NotNil(t, services.Boot)
				require.NotNil(t, services.Upload, "requestUpload is served")
				require.Nil(t, services.MatrixAccess)
				require.NotNil(t, services.outbox.handlers[app.ActivityHandlerName])
				require.NotNil(t, services.Ops, "inspectAccess is mounted")
				return
			}
			require.Nil(t, services)
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.ErrorContains(t, err, "core service identity")
		})
	}
	t.Run("no upload signing key", func(t *testing.T) {
		pool := testkit.RegistryDatabase(t)
		t.Setenv("UPLOAD_PRIVATE_KEY", "")
		services, err := buildSpacesServices(t.Context(), pool, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), cfg, zap.NewNop())
		require.Nil(t, services)
		require.ErrorContains(t, err, "UPLOAD_PRIVATE_KEY")
	})
	t.Run("missing handle", func(t *testing.T) {
		pool := testkit.RegistryDatabase(t)
		id, err := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()).ServiceActor(t.Context(), "missing-core-service")
		require.Equal(t, uuid.Nil, id)
		require.ErrorIs(t, err, domain.ErrInvalid)
	})
	t.Run("non-service actor", func(t *testing.T) {
		pool := testkit.RegistryDatabase(t)
		ctx := context.Background()
		serviceIdentityFixture(ctx, t, pool, `SELECT create_user_graph('ordinary-human','human@example.test','Ordinary','Human','Ordinary Human')`)
		id, err := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()).ServiceActor(ctx, "ordinary-human")
		require.Equal(t, uuid.Nil, id)
		require.ErrorIs(t, err, domain.ErrInvalid)
	})
	t.Run("non-service agent", func(t *testing.T) {
		pool := testkit.RegistryDatabase(t)
		serviceIdentityFixture(t.Context(), t, pool, `DO $$ DECLARE actor_ uuid:=uuidv7(); BEGIN
            INSERT INTO entity(id,entity_type,parent_id,handle,created_by)
             VALUES(actor_,'service_actor',platform_id(),'invalid-core-bot','00000000-0000-0000-0000-00000000000b');
            INSERT INTO profile(entity_id,entity_type,display_name) VALUES(actor_,'service_actor','Invalid core bot fixture');
            INSERT INTO agent(id,entity_type,kind,status,listed,discovery_scope) VALUES(actor_,'service_actor','bot','ready',false,'direct_link');
            END $$`)
		id, err := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()).ServiceActor(t.Context(), "invalid-core-bot")
		require.Equal(t, uuid.Nil, id)
		require.ErrorIs(t, err, domain.ErrInvalid)
	})
	t.Run("cancelled lookup", func(t *testing.T) {
		pool := testkit.RegistryDatabase(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		id, err := coreServiceActor(ctx, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()))
		require.Equal(t, uuid.Nil, id)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func serviceIdentityFixture(ctx context.Context, t *testing.T, pool *pgxpool.Pool, statements ...string) {
	t.Helper()
	if len(statements) == 0 {
		return
	}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	for _, statement := range statements {
		_, err = tx.Exec(ctx, statement)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(ctx))
}
