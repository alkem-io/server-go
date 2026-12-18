package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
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

func (f parkedCredentialFixture) park(t *testing.T) {
	t.Helper()
	tx := f.begin(t)
	f.snapshot(t, tx)
	require.NoError(t, f.finishParking(t.Context(), tx))
	require.NoError(t, tx.Commit(t.Context()))
}

func (f parkedCredentialFixture) grant(ctx context.Context, tx pgx.Tx, target uuid.UUID, role string) error {
	_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::public.authz_credential_role)`, f.actor, target, role)
	return err
}

func requireParkingSQLState(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *pgconn.PgError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, code, refusal.Code)
}

func TestParkingShapeRejectsLeftoverCredential(t *testing.T) {
	t.Parallel()
	f := newParkedCredentialFixture(t)
	tx := f.begin(t)
	require.NoError(t, f.grant(t.Context(), tx, entity.PlatformID, "users-admin"))
	f.snapshot(t, tx)
	requireParkingSQLState(t, f.finishParking(t.Context(), tx), "AKE05")
}

func TestParkedCredentialShapeRefusesInsert(t *testing.T) {
	t.Parallel()
	f := newParkedCredentialFixture(t)
	f.park(t)
	t.Run("platform wildcard", func(t *testing.T) {
		requireParkingSQLState(t, f.grant(t.Context(), f.begin(t), entity.PlatformID, "users-admin"), "AKR01")
	})
	t.Run("parked resource", func(t *testing.T) {
		requireParkingSQLState(t, f.grant(t.Context(), f.begin(t), f.actor, "owner"), "AKR01")
	})
}

func TestParkedActorCannotHoldAnyDeclaredCredentialRole(t *testing.T) {
	t.Parallel()
	f := newParkedCredentialFixture(t)
	f.park(t)
	tx := f.begin(t)
	ctx := t.Context()
	// Role admission uses the resource's entity and parent. These fixture spines provide each declared scope.
	target := func(kind string, parent uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile($1::public.authz_entity_type,$2,NULL,
 'Credential target',p_created_by=>bound_actor(),p_doc_type=>'richtext')`, kind, parent).Scan(&id))
		return id
	}
	var messaging uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='messaging'`).Scan(&messaging))
	platform := entity.PlatformID
	user := target("user", platform)
	space := target("space", platform)
	post := target("post", space)
	resources := []uuid.UUID{platform, user, space, post, target("organization", platform),
		target("account", user), target("space", space), target("document", post), target("room", messaging)}

	rows, err := tx.Query(ctx, `SELECT d.role::text,d.resource_type::text,picked.id
 FROM (SELECT DISTINCT role,resource_type,resource_id,parent_types FROM credential_allowed_role) d
 LEFT JOIN LATERAL (
  SELECT e.id FROM entity e JOIN entity p ON p.id=e.parent_id
  WHERE e.id=ANY($1::uuid[]) AND e.entity_type=d.resource_type AND (d.resource_id IS NULL OR e.id=d.resource_id)
    AND (d.parent_types IS NULL OR p.entity_type=ANY(d.parent_types))
  ORDER BY e.id LIMIT 1
 ) picked ON true ORDER BY d.resource_type,d.role,d.parent_types`, resources)
	require.NoError(t, err)
	type grant struct {
		Role, ResourceType string
		Resource           *uuid.UUID
	}
	grants, err := pgx.CollectRows(rows, pgx.RowToStructByPos[grant])
	require.NoError(t, err)
	require.NotEmpty(t, grants)
	for _, g := range grants {
		t.Run(g.ResourceType+"/"+g.Role, func(t *testing.T) {
			require.NotNil(t, g.Resource, "fixture must supply a resource for this declaration")
			attempt, err := tx.Begin(t.Context())
			require.NoError(t, err)
			err = f.grant(t.Context(), attempt, *g.Resource, g.Role)
			require.NoError(t, attempt.Rollback(t.Context()))
			requireParkingSQLState(t, err, "AKR01")
		})
	}
}
