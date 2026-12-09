package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func runtimeStartupAccountReconciliation(t *testing.T, pool *pgxpool.Pool, admin string, actor, external uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	missingActor, missingExternal := convOtherActor(t, pool, "missing-authority", "Missing Authority")
	_, err := pool.Exec(ctx, `UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=ANY($1)`, []uuid.UUID{actor, missingActor})
	require.NoError(t, err)
	check := func(id uuid.UUID, state string) {
		t.Helper()
		var got, entityType string
		require.NoError(t, pool.QueryRow(ctx, `SELECT b.state,e.entity_type::text FROM identity_binding b
 JOIN entity e ON e.id=b.actor_id WHERE b.actor_id=$1`, id).Scan(&got, &entityType))
		require.Equal(t, state, got)
		require.Equal(t, "user", entityType, "reconciliation never parks")
	}
	var preview bytes.Buffer
	require.NoError(t, runIdentityCommand(ctx, []string{"reconcile-unconfirmed"}, &preview))
	require.Contains(t, preview.String(), actor.String()+" kratos "+external.String())
	require.Contains(t, preview.String(), missingActor.String()+" kratos "+missingExternal.String())
	require.Contains(t, preview.String(), "Preview only")
	check(actor, "unconfirmed")
	check(missingActor, "unconfirmed")

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	t.Setenv("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", unavailable.URL)
	var output bytes.Buffer
	require.ErrorContains(t, runIdentityCommand(ctx, []string{"reconcile-unconfirmed", "--confirm"}, &output), "503")
	check(actor, "unconfirmed")
	check(missingActor, "unconfirmed")

	t.Setenv("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", admin)
	require.NoError(t, runIdentityCommand(ctx, []string{"reconcile-unconfirmed", "--confirm"}, &output))
	check(actor, "bound")
	check(missingActor, "deleted")
	output.Reset()
	require.NoError(t, runIdentityCommand(ctx, []string{"reconcile-unconfirmed", "--confirm"}, &output))
	require.Empty(t, output.String(), "completed bindings are no longer candidates")
}
