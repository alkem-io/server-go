package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/testkit"
)

type actorFactsFixture struct {
	pool    *pgxpool.Pool
	actors  []uuid.UUID
	payload string
}

func newActorFactsFixture(t *testing.T) (*actorFactsFixture, context.Context) {
	return newActorFactsFixtureOnPool(t, testkit.RegistryDatabase(t))
}

func newActorFactsFixtureOnPool(t *testing.T, pool *pgxpool.Pool) (*actorFactsFixture, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	var err error
	actorFactsNoError(t, pool.Ping(ctx))
	testkit.RequireSchema(t, ctx, pool)
	f := &actorFactsFixture{pool: pool}
	for range 2 {
		name := "facts-" + uuid.NewString()
		var actor uuid.UUID
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Frozen','Actor','Frozen Actor')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&actor)
		})
		actorFactsNoError(t, err)
		f.actors = append(f.actors, actor)
	}
	err = pool.QueryRow(ctx, `SELECT jsonb_build_object('refs',jsonb_build_object('actors',to_jsonb($1::uuid[])),
		'actor_facts',jsonb_build_object(($1::uuid[])[1]::text,'{"display_name":"Frozen Actor"}'::jsonb,
		($1::uuid[])[2]::text,'{"display_name":"Other Actor"}'::jsonb))::text`, f.actors).Scan(&f.payload)
	actorFactsNoError(t, err)
	return f, ctx
}

func (f *actorFactsFixture) begin(t *testing.T, ctx context.Context) pgx.Tx {
	t.Helper()
	tx, err := f.pool.Begin(ctx)
	actorFactsNoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func actorFactsNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
