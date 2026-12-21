package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

type writeEntryTrace struct {
	mu      sync.Mutex
	queries []string
}

func (t *writeEntryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	t.queries = append(t.queries, data.SQL)
	t.mu.Unlock()
	return ctx
}
func (*writeEntryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func requireActorContextInvariant(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, app.ErrActorUnbound)
	require.NotErrorIs(t, err, domain.ErrForbidden)
	require.NotErrorIs(t, err, domain.ErrInvalid)
}

func TestWriteEntryBindsOnceBeforeReadsAndReusesOnlyTheSamePair(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	actor, _ := modelUser(t, base)
	requester, _ := modelUser(t, base)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: requester, Effective: actor})
	trace := &writeEntryTrace{}
	cfg := base.Config().Copy()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = trace
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	for _, session := range []bool{false, true} {
		t.Run(map[bool]string{false: "source", true: "session"}[session], func(t *testing.T) {
			trace.queries = nil
			callback := func(ctx context.Context, tx *pgscope.View) error {
				bound := store.BindView(tx)
				var actual app.ActingIdentity
				var isolation string
				require.NoError(t, tx.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid,current_setting('transaction_isolation')`).Scan(&actual.Requester, &actual.Effective, &isolation))
				require.Equal(t, app.ActingIdentity{Requester: requester, Effective: actor}, actual)
				require.Equal(t, "read committed", isolation)
				require.NoError(t, bound.WithReadTransaction(ctx, func(ctx context.Context, inner *BoundStore) error {
					require.Same(t, tx, inner.db)
					return inner.db.Use(ctx, func(context.Context, *pgscope.View) error { return nil })
				}))
				for _, changed := range []app.ActingIdentity{{Requester: actor, Effective: actor}, {Requester: requester, Effective: requester}} {
					rebound := app.WithActor(ctx, app.ActorContext{Requester: changed.Requester, Effective: changed.Effective})
					requireActorContextInvariant(t, bound.WithTx(rebound, func(context.Context, app.Transaction) error { t.Fatal("rebound write ran"); return nil }))
					requireActorContextInvariant(t, bound.WithReadTransaction(rebound, func(context.Context, *BoundStore) error { t.Fatal("rebound read ran"); return nil }))
				}
				rollback := errors.New("savepoint rollback")
				require.ErrorIs(t, tx.WithSavepoint(ctx, func(ctx context.Context, nested *pgscope.View) error {
					require.NoError(t, store.BindView(nested).WithTx(ctx, func(context.Context, app.Transaction) error {
						return nil
					}))
					return rollback
				}), rollback)
				return tx.WithSavepoint(ctx, func(ctx context.Context, committed *pgscope.View) error {
					return store.BindView(committed).WithTx(ctx, func(context.Context, app.Transaction) error { return nil })
				})
			}
			if session {
				require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, s *pgscope.Session) error { return s.Write(ctx, 5*time.Second, callback) }))
			} else {
				require.NoError(t, source.Write(ctx, 5*time.Second, callback))
			}
			var pair, writeActor int
			for _, q := range trace.queries {
				if strings.Contains(q, "set_config('app.actor'") {
					pair++
					require.Contains(t, q, "set_write_actor($1::uuid)", "write entry binds the pair and SQL write actor in one statement")
				}
				if strings.Contains(q, "set_write_actor(") {
					writeActor++
				}
			}
			require.Equal(t, 1, pair, "reads and savepoint reuse do not rebind the pair")
			require.Equal(t, 1, writeActor, "the write actor is bound once at entry")
		})
	}
	var leaked bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NOT NULL OR nullif(current_setting('app.requester',true),'') IS NOT NULL`).Scan(&leaked))
	require.False(t, leaked)
	for _, entry := range []struct {
		actor app.ActorContext
		want  error
	}{
		{app.ActorContext{}, app.ErrActorUnbound},
		{app.ActorContext{Anonymous: true}, domain.ErrForbidden},
	} {
		require.ErrorIs(t, store.WithTx(app.WithActor(t.Context(), entry.actor), func(context.Context, app.Transaction) error { t.Fatal("invalid identity entered callback"); return nil }), entry.want)
	}
}

func TestSettingWriterRollsBack(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	actor, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	var attr uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM attribute_type WHERE namespace='core' AND name='user_settings'`).Scan(&attr))
	_, err := store.Notifications().SetEntitySetting(ctx, actor, attr, []byte(`{"communication":{"allow_other_users_to_send_messages":false}}`), &actor)
	require.NoError(t, err)
	rollback := errors.New("after settings")
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		if _, err := tx.(*transaction).Notifications().SetEntitySetting(ctx, actor, attr, []byte(`{}`), &actor); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	var actual string
	require.NoError(t, pool.QueryRow(ctx, `SELECT value::text FROM entity_attribute WHERE entity_id=$1 AND attribute_type_id=$2`, actor, attr).Scan(&actual))
	require.JSONEq(t, `{"communication":{"allow_other_users_to_send_messages":false}}`, actual)
}
