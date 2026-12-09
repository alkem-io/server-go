package spine_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/spine"
	"github.com/alkem-io/server-go/internal/testkit"
)

func actorTransaction(t *testing.T, pool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}) (pgx.Tx, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var executor uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' AND handle='core'`).Scan(&executor))
	return tx, executor
}

func TestUnrecordedMarkersAreFinalData(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `DO $$ DECLARE item record; BEGIN FOR item IN
 SELECT c.relname,t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND NOT t.tgisinternal AND t.tgconstraint=0
 LOOP EXECUTE format('ALTER TABLE public.%I DISABLE TRIGGER %I',item.relname,item.tgname);END LOOP;END $$`)
	require.NoError(t, err)
	markers, err := spine.MaterializeActors(t.Context(), tx)
	require.NoError(t, err)
	require.Len(t, markers, 7)
	var parked, profiles int
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT count(*),count(p.entity_id) FROM entity_marker m JOIN entity e ON e.id=m.entity_id JOIN parked_actor a ON a.id=e.id LEFT JOIN profile p ON p.entity_id=e.id WHERE m.name LIKE 'legacy-unrecorded-%' AND e.entity_type='parked_actor' AND a.mode='scrub' AND e.created_by=a.parked_by`).Scan(&parked, &profiles))
	require.Equal(t, 7, parked)
	require.Zero(t, profiles)
	_, err = tx.Exec(t.Context(), `SET CONSTRAINTS ALL IMMEDIATE`)
	require.NoError(t, err)
}
