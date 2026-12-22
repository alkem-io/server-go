package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCoreIdentityReadsSeededSessionPolicy(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(source), store)
	policy, err := lookups.SessionPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, session.Policy{GuestIdleTTL: 24 * time.Hour, GuestAbsoluteTTL: 7 * 24 * time.Hour, Freshness: 15 * time.Minute}, policy)
}
