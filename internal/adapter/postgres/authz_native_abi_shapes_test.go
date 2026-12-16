package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The native entries' ABI edges, each on one warm connection inside a rolled-back change.
// A guarded composite matches exactly: an added, renamed or dropped attribute
// refuses 42804, a dropped one even when its field is re-added later, and authz_kind_audience (renamed or dropped) is
// guarded like every decoded composite; the argument-only refusals come
// before the catalog check, which still comes before any composite is decoded.
func TestNativeABIShapes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	var actor uuid.UUID
	var subject string
	require.NoError(t, conn.QueryRow(ctx, `SELECT e.id, public.authz_subject_row(e.id)::text FROM entity e
 JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE c.is_actor ORDER BY e.id LIMIT 1`).Scan(&actor, &subject))
	check := func(tx pgx.Tx, proofs string) error {
		_, err := tx.Exec(ctx, `SELECT count(*) FROM public.authz_native_check($1::text::public.authz_subject,
 ARRAY[ROW(platform_id(),'READ')::public.authz_demand],`+proofs+`)`, subject)
		return err
	}
	code := func(err error) string {
		var refused *pgconn.PgError
		if err == nil {
			return "answered"
		}
		if errors.As(err, &refused) {
			return refused.Code
		}
		return err.Error()
	}
	inChange := func(name, change string, ask func(*testing.T, pgx.Tx)) {
		t.Run(name, func(t *testing.T) {
			tx, err := conn.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.Background()) }()
			if change != "" {
				_, err = tx.Exec(ctx, change)
				require.NoError(t, err, name)
			}
			ask(t, tx)
		})
	}
	inChange("a trailing carrier field", `ALTER TYPE public.authz_carrier ADD ATTRIBUTE extra integer`, func(t *testing.T, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `SELECT public.authz_native_carrier($1)`, actor)
		require.Equal(t, "42804", code(err))
	})
	for _, change := range []string{
		`ALTER TYPE public.authz_kind_audience RENAME ATTRIBUTE kind TO kind_moved`,
		`ALTER TYPE public.authz_kind_audience RENAME ATTRIBUTE audiences TO audiences_moved`,
		`ALTER TYPE public.authz_kind_audience DROP ATTRIBUTE audiences CASCADE`,
	} {
		inChange(change, change, func(t *testing.T, tx pgx.Tx) { require.Equal(t, "42804", code(check(tx, "false")), change) })
	}
	// a dropped slot in the required prefix whose field survives at a later ordinal: decoding by the fixed position would
	// read the dropped slot
	inChange("a dropped required slot re-added later", `ALTER TYPE public.authz_subject DROP ATTRIBUTE mask;
 ALTER TYPE public.authz_subject ADD ATTRIBUTE mask public.authz_delegation_mask`, func(t *testing.T, tx pgx.Tx) {
		require.Equal(t, "42804", code(check(tx, "false")))
	})
	// any dropped attribute of a guarded composite fails closed (the single migration
	// creates every type fresh, so a dropped slot never occurs in a real database)
	inChange("a dropped trailing attribute", `ALTER TYPE public.authz_carrier ADD ATTRIBUTE extra integer;
 ALTER TYPE public.authz_carrier DROP ATTRIBUTE extra`, func(t *testing.T, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `SELECT public.authz_native_carrier($1)`, actor)
		require.Equal(t, "42804", code(err))
	})
	inChange("unaltered", "", func(t *testing.T, tx pgx.Tx) { require.NoError(t, check(tx, "false")) })
	const moved = `ALTER TABLE public.credential RENAME COLUMN expires_at TO expires_at_moved`
	inChange("proof mode still checks the catalog", moved, func(t *testing.T, tx pgx.Tx) { require.Equal(t, "42804", code(check(tx, "true"))) })
	inChange("missing input before the catalog", moved, func(t *testing.T, tx pgx.Tx) {
		_, err := tx.Exec(ctx, `SELECT count(*) FROM public.authz_native_check(NULL::public.authz_subject,
 ARRAY[ROW(platform_id(),'READ')::public.authz_demand],false)`)
		require.Equal(t, "22023", code(err))
	})
	inChange("the catalog before any composite", moved, func(t *testing.T, tx pgx.Tx) { require.Equal(t, "42804", code(check(tx, "false"))) })
}
