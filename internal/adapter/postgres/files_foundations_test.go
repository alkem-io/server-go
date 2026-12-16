package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestFileFoundationsAttestationLifecycle(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	var issuer, valid uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Signature','Owner','Signature owner')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&issuer))
	// trust.holder_attribute is gone; org_verified is the remaining
	// sd_jwt_vc attestation kind.
	for _, state := range []string{"valid", "cancelled", "failed"} {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO attestation
 (kind_id,subject_entity_id,issuer_actor_id,format,status)
 SELECT id,$1,$1,'sd_jwt_vc',$2 FROM attribute_type
 WHERE namespace='trust' AND name='org_verified' RETURNING id`, issuer, state).Scan(&id))
		if state == "valid" {
			valid = id
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO attestation
 (kind_id,subject_entity_id,issuer_actor_id,format,status)
 SELECT id,$1,$1,'sd_jwt_vc','undeclared' FROM attribute_type
 WHERE namespace='trust' AND name='org_verified'`, issuer)
	var cause *pgconn.PgError
	require.ErrorAs(t, err, &cause)
	require.Equal(t, "23503", cause.Code)
	_, err = pool.Exec(ctx, `UPDATE attestation SET status='cancelled' WHERE id=$1`, valid)
	require.ErrorAs(t, err, &cause)
	require.Equal(t, "AKT01", cause.Code)
	var state string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM attestation WHERE id=$1`, valid).Scan(&state))
	require.Equal(t, "valid", state)
}
