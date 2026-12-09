package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

type parkedCredentialFixture struct {
	pool  *pgxpool.Pool
	actor uuid.UUID
	email string
}

func newParkedCredentialFixture(t *testing.T) parkedCredentialFixture {
	t.Helper()
	f := parkedCredentialFixture{pool: testkit.RegistryDatabase(t), actor: uuid.New()}
	f.email = f.actor.String() + "@parked-shape.test"
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT create_entity_with_profile('user',platform_id(),$1,'Parked credential fixture',p_id=>$2,p_created_by=>$2)`, "parked-"+f.actor.String(), f.actor).Scan(&f.actor))
	_, err = tx.Exec(t.Context(), `INSERT INTO "user"(id,email,status) VALUES($1,$2,'active')`, f.actor, f.email)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	return f
}

func (f parkedCredentialFixture) begin(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), `SELECT set_config('app.requester','00000000-0000-0000-0000-00000000000b',true),set_config('app.actor','00000000-0000-0000-0000-00000000000b',true)`)
	require.NoError(t, err)
	return tx
}

func (f parkedCredentialFixture) snapshot(t *testing.T, tx pgx.Tx) {
	t.Helper()
	_, err := tx.Exec(t.Context(), `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
 SELECT u.id,'user','kept',now(),'00000000-0000-0000-0000-00000000000b',
 (to_jsonb(u)-'id')||jsonb_build_object('handle',e.handle) FROM "user" u JOIN entity e ON e.id=u.id WHERE u.id=$1`, f.actor)
	require.NoError(t, err)
}

func (f parkedCredentialFixture) finishParking(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=$1`, f.actor); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, f.actor); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SET CONSTRAINTS parked_actor_shape,entity_parking_shape,user_parking_shape IMMEDIATE`)
	return err
}

// credential inserts the fixture's grant: users-admin on the platform as holder, or, with resource, the one role a user
// resource admits (the user owning itself; R2-AUTHZ-6 refuses any undeclared role at insert with AKR01).
func (f parkedCredentialFixture) credential(t *testing.T, tx pgx.Tx, resource bool) (uuid.UUID, error) {
	t.Helper()
	actor, target, role := f.actor, uuid.MustParse("00000000-0000-0000-0000-000000000001"), "users-admin"
	if resource {
		target, role = f.actor, "owner"
	}
	var id uuid.UUID
	err := tx.QueryRow(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::public.authz_credential_role) RETURNING id`, actor, target, role).Scan(&id)
	return id, err
}

func parkedShapeRefused(t *testing.T, err error) {
	t.Helper()
	var refusal *pgconn.PgError
	require.ErrorAs(t, err, &refusal)
	// The parking shape refuses (AKE05); a role the resource does not declare is refused at insert (AKR01); a credential
	// that waited on the entity row while its holder was parked is refused by the typed credential's composite key,
	// whose filled holder type no longer matches the entity (23503).
	require.Contains(t, []string{"AKE05", "AKR01", "23503"}, refusal.Code)
}

func TestParkedCredentialShapeConstraintBoundary(t *testing.T) {
	for _, resource := range []bool{false, true} {
		name := "holder"
		if resource {
			name = "resource"
		}
		for _, immediate := range []bool{false, true} {
			boundary := "commit"
			if immediate {
				boundary = "immediate"
			}
			t.Run(name+"/"+boundary, func(t *testing.T) {
				f := newParkedCredentialFixture(t)
				park := f.begin(t)
				f.snapshot(t, park)
				require.NoError(t, f.finishParking(t.Context(), park))
				require.NoError(t, park.Commit(t.Context()))
				tx := f.begin(t)
				if _, err := f.credential(t, tx, resource); err != nil {
					parkedShapeRefused(t, err)
					require.NoError(t, tx.Rollback(t.Context()))
				} else if immediate {
					_, err := tx.Exec(t.Context(), `SET CONSTRAINTS credential_parking_shape IMMEDIATE`)
					parkedShapeRefused(t, err)
					require.NoError(t, tx.Rollback(t.Context()))
				} else {
					parkedShapeRefused(t, tx.Commit(t.Context()))
				}
				var count int
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 OR resource_id=$1`, f.actor).Scan(&count))
				require.Zero(t, count)
			})
		}
	}
}

func TestParkedCredentialShapeAllowsAtomicCleanup(t *testing.T) {
	f := newParkedCredentialFixture(t)
	park := f.begin(t)
	f.snapshot(t, park)
	require.NoError(t, f.finishParking(t.Context(), park))
	require.NoError(t, park.Commit(t.Context()))
	tx := f.begin(t)
	id, err := f.credential(t, tx, false)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `UPDATE credential SET expires_at=now()+interval '1 day' WHERE id=$1`, id)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `DELETE FROM credential WHERE id=$1`, id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
}
