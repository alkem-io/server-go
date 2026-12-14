package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The request's resource is its tree parent, so the former unique index uq_membership_request_open
// (resource, addressee, kind over open states) is enforced by the request guard: a second open request for the same
// resource, addressee and kind is refused; another addressee or another kind is admitted.
func TestOpenRequestKeyIsUniquePerResourceAddresseeAndKind(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	const create = `SELECT create_membership_request($1,'00000000-0000-0000-0000-000000000001',$2,NULL,$3,'{}',
 NULL,NULL,NULL,'00000000-0000-0000-0000-00000000000b',now(),NULL,$4)`
	application := func(email string) error {
		_, err := pool.Exec(ctx, create, uuid.New(), "membership_application", email, nil)
		return err
	}
	require.NoError(t, application("first@example.test"))
	err := application("first@example.test")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23505", pgErr.Code)
	require.NoError(t, application("second@example.test"))
	_, err = pool.Exec(ctx, create, uuid.New(), "membership_invitation", "first@example.test", false)
	require.NoError(t, err)
	var open int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id
 WHERE e.parent_id='00000000-0000-0000-0000-000000000001' AND r.email='first@example.test'`).Scan(&open))
	require.Equal(t, 2, open)
}
