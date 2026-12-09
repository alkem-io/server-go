package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type nativeIdentityFixture struct {
	pool        *pgxpool.Pool
	store       *Store
	grantRef    app.DeviceGrantRef
	actor, room uuid.UUID
}

func newNativeIdentityFixture(t *testing.T) nativeIdentityFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	room, actor := nativeWriterRoom(t, pool)
	source := pgscope.New(pool)
	data, err := LoadRegistryDeclarations(context.Background(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(data)
	return (nativeIdentityFixture{pool: pool, store: store, room: room}).withBearer(t, actor)
}

func (f nativeIdentityFixture) withBearer(t *testing.T, actor uuid.UUID) nativeIdentityFixture {
	t.Helper()
	f.actor = actor
	f.grantRef = app.DeviceGrantRef{ClientID: "element", ConsentRequestID: uuid.New()}
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,'native-writer-device',jsonb_build_object('requester',$1::uuid,'provider_subject',$2::uuid,
 'consent_request_id',$3::uuid,'client_id',$4::text,'state','live','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`, actor, uuid.New(), f.grantRef.ConsentRequestID, f.grantRef.ClientID)
	require.NoError(t, err)
	return f
}

func (f nativeIdentityFixture) context(ctx context.Context) context.Context {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: f.actor, Effective: f.actor})
	return app.WithMessageIdentity(ctx, app.MessageIdentity{Transport: app.MessageTransportMatrix, DeviceID: "native-writer-device",
		Authority: app.MessageAuthorityBearer, GrantRef: &f.grantRef})
}

func nativeWriterRoom(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	var owner, account, actor, room uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
 FROM create_user_graph($1,$2,'Room','Owner','Room Owner') g`, "writer-owner-"+uuid.NewString(), uuid.NewString()+"@test.invalid").Scan(&owner, &account); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Message','Author','Message Author')->>'user_id')::uuid`,
			"writer-author-"+uuid.NewString(), uuid.NewString()+"@test.invalid").Scan(&actor)
	}))
	ctx = app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: owner, Effective: owner}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_write_actor($1)`, owner); err != nil {
			return err
		}
		var space uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Writer space',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>$2,p_created_by=>$3)`,
			"writer-"+uuid.NewString(), account, owner).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Writer space',p_created_by=>'00000000-0000-0000-0000-00000000000b'),'updates') RETURNING id`, space).Scan(&room); err != nil {
			return err
		}
		// The updates room inherits the parent space's credentials.
		_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, actor, space)
		return err
	}))
	return room, actor
}
