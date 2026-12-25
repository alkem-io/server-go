package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestActorAdmissionReadsCurrentLinkageAndLivenessInAutocommit(t *testing.T) {
	t.Parallel()
	ctx, owner, _, binding, _ := captureFixture(t)
	cfg := owner.Config().Copy()
	cfg.ConnConfig.Tracer = SQLTracer{}
	cfg.AfterConnect = pgscope.PrepareConnection
	cfg.MinConns, cfg.MaxConns = 0, 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, pool.Ping(ctx))
	runtime := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	resolver := &app.ActorResolver{Actors: runtime}
	stats := &app.SQLStats{}
	resolve := func(actor, external uuid.UUID) (app.ActorContext, error) {
		return resolver.Resolve(app.WithSQLStats(t.Context(), stats), actor, external)
	}
	assertScopeCleared := func() {
		t.Helper()
		var cleared bool
		err := pool.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NULL
   AND nullif(current_setting('app.requester',true),'') IS NULL`).Scan(&cleared)
		require.NoError(t, err)
		require.True(t, cleared)
	}
	actor, err := resolve(binding.ActorID, binding.IdentityID)
	require.NoError(t, err)
	require.Equal(t, binding.ActorID, actor.Requester)
	require.Equal(t, binding.ActorID, actor.Effective)
	require.Equal(t, binding.IdentityID, actor.KratosID)
	queries, _ := stats.Snapshot()
	require.Equal(t, 1, queries, "check linkage and actor liveness in one read")
	require.Zero(t, stats.Controls(), "admission uses autocommit")
	assertScopeCleared()
	for _, unknown := range []uuid.UUID{uuid.New(), uuid.Nil, entity.AnonymousActorID} {
		actor, err = resolve(unknown, uuid.Nil)
		require.ErrorIs(t, err, app.ErrUnauthenticated)
		require.Equal(t, app.ActorContext{}, actor)
	}
	for _, pair := range [][2]uuid.UUID{{binding.ActorID, uuid.New()}, {captureCore, binding.IdentityID}} {
		actor, err = resolve(pair[0], pair[1])
		require.ErrorIs(t, err, app.ErrUnauthenticated, "missing or changed linkage is a refusal, not an outage")
		require.Equal(t, app.ActorContext{}, actor)
	}
	var nonactor uuid.UUID
	require.NoError(t, owner.QueryRow(ctx, `SELECT public.platform_id()`).Scan(&nonactor))
	_, err = resolve(nonactor, uuid.Nil)
	require.ErrorIs(t, err, app.ErrUnauthenticated, "a known nonactor must not be admitted")
	mutate := func(statement string) {
		t.Helper()
		tx, err := owner.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, statement, binding.ActorID)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
	}
	// The user lifecycle has only its active state. Exercise liveness by changing that
	// state's principal declaration in the isolated fixture. A lifecycle state is a
	// type-level declaration, built once per backend, so each change is asked on a
	// fresh backend.
	program := func(statement string) {
		t.Helper()
		mutate(statement)
		pool.Reset()
	}
	program(`UPDATE lifecycle_state SET principal=false WHERE (kind,state)=(
	 SELECT c.lifecycle_kind,u.status FROM "user" u JOIN entity e USING(id)
	 JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE u.id=$1)`)
	_, err = resolve(binding.ActorID, binding.IdentityID)
	require.ErrorIs(t, err, app.ErrUnauthenticated, "a still-linked inactive actor must be refused")
	program(`UPDATE lifecycle_state SET principal=true WHERE (kind,state)=(
	 SELECT c.lifecycle_kind,u.status FROM "user" u JOIN entity e USING(id)
	 JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE u.id=$1)`)
	// the fresh backend admits once, so the linkage edits below are read by a warm one
	_, err = resolve(binding.ActorID, binding.IdentityID)
	require.NoError(t, err, "the restored live actor is admitted again")
	mutate(`UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=$1`)
	_, err = resolve(binding.ActorID, binding.IdentityID)
	require.NoError(t, err, "unconfirmed binding retains the issued nondeleted linkage contract")
	mutate(`UPDATE identity_binding SET state='deleted',deleted_at=now() WHERE actor_id=$1`)
	_, err = resolve(binding.ActorID, binding.IdentityID)
	require.ErrorIs(t, err, app.ErrUnauthenticated)
	actor, err = resolve(captureCore, uuid.Nil)
	require.NoError(t, err, "a generic ready service actor does not require a Kratos subject")

	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var guest uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_guest_graph('Admission guest',$1,$2)`, uuid.NewString(), time.Now().Add(time.Hour)).Scan(&guest))
	require.NoError(t, tx.Commit(ctx))
	actor, err = resolve(guest, uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, guest, actor.Requester)
	require.False(t, actor.Anonymous)

	closed, err := pgxpool.NewWithConfig(ctx, owner.Config().Copy())
	require.NoError(t, err)
	closed.Close()
	resolver.Actors = NewStore(pgscope.New(closed), deploymentconfig.DefaultCorePolicy())
	_, err = resolve(guest, uuid.Nil)
	require.Error(t, err)
	require.NotErrorIs(t, err, app.ErrUnauthenticated, "database failure must remain distinguishable from an invalid actor")

	assertScopeCleared()
}

// #354: since #296 a signed-in request's admission also probed the user table for the address only an unlinked
// sign-in needs; the session's admission reads its binding by key and never the user table.
func TestSignedInAdmissionReadsTheBindingAndNotTheUser(t *testing.T) {
	t.Parallel()
	ctx, owner, _, _, _ := captureFixture(t)
	conn, err := owner.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	// a raw simple query: the statement's $n parameters stay unbound, as EXPLAIN (GENERIC_PLAN) plans them
	results, err := conn.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF, FORMAT JSON) "+sqlc.ReadActorAdmission).ReadAll()
	require.NoError(t, err)
	require.Len(t, results, 1)
	var plan any
	require.NoError(t, json.Unmarshal(results[0].Rows[0][0], &plan))
	relations := map[string]bool{}
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			if name, ok := n["Relation Name"].(string); ok {
				relations[name] = true
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(plan)
	require.True(t, relations["identity_binding"], "the sign-in cutoffs are read from the binding")
	require.False(t, relations["user"], "the session's admission does not read the user's address")
}
