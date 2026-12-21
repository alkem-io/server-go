package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeMatrixDeviceDirectoryReadsOneScopedStatement(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	actor, _ := modelUser(t, pool)
	other, _ := modelUser(t, pool)
	subject := uuid.New()
	poolConfig := pool.Config()
	poolConfig.ConnConfig.Tracer = SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), config.DefaultCorePolicy())

	claim := func(account, providerSubject uuid.UUID, deviceID string) (app.ActorContext, app.DeviceGrant) {
		t.Helper()
		actorContext := app.ActorContext{Requester: account, Effective: account, KratosID: providerSubject}
		grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: uuid.New()},
			RequesterID: account, EffectiveID: account, Subject: providerSubject, DeviceID: deviceID}
		_, err := store.DeviceGrants().ClaimDeviceGrant(app.WithActor(t.Context(), actorContext), grant)
		require.NoError(t, err)
		return actorContext, grant
	}
	for _, entry := range []struct {
		account, providerSubject uuid.UUID
		deviceID                 string
	}{{actor, subject, "LIVE-2"}, {actor, subject, "LIVE-1"}, {actor, subject, "REVOKED"},
		{actor, uuid.New(), "OTHER-SUBJECT"}, {other, subject, "OTHER-ACCOUNT"}} {
		actorContext, grant := claim(entry.account, entry.providerSubject, entry.deviceID)
		ctx := app.WithActor(t.Context(), actorContext)
		require.NoError(t, store.DeviceGrants().PromoteDeviceGrant(ctx, grant))
		if entry.deviceID == "REVOKED" {
			require.NoError(t, store.DeviceGrants().MarkDeviceGrantRevoked(ctx, grant))
		}
	}
	actorContext, _ := claim(actor, subject, "CLAIMING")
	ctx := app.WithActor(t.Context(), actorContext)
	require.NoError(t, store.WithReadScope(ctx, func(ctx context.Context) error {
		stats := new(app.SQLStats)
		listed, err := store.LiveMatrixDeviceIDs(app.WithSQLStats(ctx, stats))
		require.NoError(t, err)
		require.Equal(t, []string{"LIVE-1", "LIVE-2"}, listed)
		sends, _ := stats.Snapshot()
		require.Equal(t, 1, sends, "one directory statement after binding the actor")
		return nil
	}))
	_, err = store.LiveMatrixDeviceIDs(t.Context())
	require.ErrorIs(t, err, domain.ErrForbidden)
}
