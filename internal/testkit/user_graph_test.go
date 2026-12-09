package testkit_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSeedUserGraphCommitsOwnershipAndRollsBackInvalidGraph(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	external := uuid.New()
	u := &user.User{Email: "fixture@example.test", FirstName: "Fixture", LastName: "Owner", KratosIdentityID: &external}
	id, err := testkit.SeedUserGraph(ctx, pool, u, "Fixture owner")
	require.NoError(t, err)
	require.Equal(t, u.ID, id)
	var valid bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM account a JOIN entity e ON e.id=a.id
 JOIN credential c ON c.resource_id=a.id AND c.actor_id=e.parent_id
 JOIN identity_binding b ON b.actor_id=e.parent_id
 WHERE e.parent_id=$1 AND c.role::public.authz_relation='owner'
 AND c.expires_at IS NULL
 AND b.provider='kratos' AND b.external_id=$2)`, id, external.String()).Scan(&valid))
	require.True(t, valid)
	var before, after int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity`).Scan(&before))
	duplicate := &user.User{Email: u.Email, FirstName: "Duplicate", LastName: "Owner"}
	_, err = testkit.SeedUserGraph(ctx, pool, duplicate, "Duplicate owner")
	require.Error(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity`).Scan(&after))
	require.Equal(t, before, after)
}
