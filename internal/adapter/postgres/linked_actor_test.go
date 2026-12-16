package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestLinkedActorReadsRetainedUserBindingWithoutActorScope(t *testing.T) {
	t.Parallel()
	ctx, owner, runtime, binding, _ := captureFixture(t)
	runtime.transactionBound = time.Second
	lookups := NewIdentityLookups(pgscope.NewIdentityQueries(runtime.source), runtime)
	linked := app.NewLinkedIdentityService(lookups)
	actual, err := linked.Linked(t.Context(), binding.IdentityID)
	require.NoError(t, err)
	require.Equal(t, binding.ActorID, actual)
	_, err = linked.Linked(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
	mutate := func(statements ...string) {
		t.Helper()
		tx, err := owner.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
		require.NoError(t, err)
		for _, statement := range statements {
			_, err = tx.Exec(ctx, statement, binding.ActorID)
			require.NoError(t, err)
		}
		require.NoError(t, tx.Commit(ctx))
	}
	mutate(`UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=$1`)
	actual, err = linked.Linked(t.Context(), binding.IdentityID)
	require.NoError(t, err)
	require.Equal(t, binding.ActorID, actual)
	mutate(`UPDATE identity_binding SET state='deleted',deleted_at=now() WHERE actor_id=$1`)
	_, err = linked.Linked(t.Context(), binding.IdentityID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	// The existing checked finder also returns parked bindings. Linkage keeps
	// its original user-specialization requirement rather than widening to them.
	parkedExternal := uuid.New()
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	var parked uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('user',platform_id(),NULL,'Retained parked linkage',p_id=>$1,p_created_by=>$1)`,
		uuid.Must(uuid.NewV7())).Scan(&parked))
	_, err = tx.Exec(ctx, `INSERT INTO "user"(id,email,status) VALUES($1,'parked-linkage@example.test','active')`, parked)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, parked, parkedExternal.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
 SELECT u.id,'user','kept',now(),$2,(to_jsonb(u)-ARRAY['id','verified_by'])||jsonb_build_object('handle',e.handle)
 FROM "user" u JOIN entity e ON e.id=u.id WHERE u.id=$1`, parked, captureCore)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor' WHERE id=$1`, parked)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, parked)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	_, err = linked.Linked(t.Context(), parkedExternal)
	require.ErrorIs(t, err, domain.ErrNotFound)
}
