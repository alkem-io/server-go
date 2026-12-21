package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type viewResultScanner struct {
	connection *pgx.Conn
	value      int
	failure    error
}

func (s *viewResultScanner) ScanRow(rows pgx.Rows) error {
	s.connection = rows.Conn()
	if s.failure != nil {
		return s.failure
	}
	return rows.Scan(&s.value)
}

func TestViewResultsCannotExposeTheHeldConnection(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)
	require.NoError(t, source.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
		t.Run("query connection", func(t *testing.T) {
			rows, err := view.Query(ctx, `SELECT 1`)
			require.NoError(t, err)
			defer rows.Close()
			require.Nil(t, rows.Conn(), "the result cannot yield an unchecked SQL connection")
		})
		t.Run("query scanner", func(t *testing.T) {
			rows, err := view.Query(ctx, `SELECT 41 UNION ALL SELECT 42`)
			require.NoError(t, err)
			defer rows.Close()
			require.True(t, rows.Next())
			scanner := &viewResultScanner{}
			require.NoError(t, rows.Scan(scanner))
			require.Nil(t, scanner.connection, "RowScanner receives only the safe result facade")
			require.Equal(t, 41, scanner.value)
			require.True(t, rows.Next())
			var value int
			require.NoError(t, rows.Scan(&value))
			require.Equal(t, 42, value)
			require.False(t, rows.Next())
			require.NoError(t, rows.Err())
		})
		t.Run("row", func(t *testing.T) {
			row := view.QueryRow(ctx, `SELECT 43`)
			_, raw := any(row).(interface{ Conn() *pgx.Conn })
			require.False(t, raw, "a scalar result has no raw connection method")
			scanner := &viewResultScanner{}
			require.NoError(t, row.Scan(scanner))
			require.Nil(t, scanner.connection, "scalar RowScanner receives only the safe result facade")
			require.Equal(t, 43, scanner.value)
		})

		t.Run("scanner error remains fatal", func(t *testing.T) {
			rows, err := view.Query(ctx, `SELECT 1 UNION ALL SELECT 2`)
			require.NoError(t, err)
			defer rows.Close()
			require.True(t, rows.Next())
			failure := errors.New("scanner rejected row")
			scanner := &viewResultScanner{failure: failure}
			require.ErrorIs(t, rows.Scan(scanner), failure)
			require.Nil(t, scanner.connection)
			require.False(t, rows.Next())
			require.ErrorIs(t, rows.Err(), failure)
			require.ErrorIs(t, view.QueryRow(ctx, `SELECT 1`).Scan(scanner), failure)
			var one int
			require.NoError(t, view.QueryRow(ctx, `SELECT 1`).Scan(&one))
			require.Equal(t, 1, one, "a decoder error closes its cursor without aborting the parent transaction")
		})

		t.Run("pgx collection scanners", func(t *testing.T) {
			rows, err := view.Query(ctx, `SELECT 44 AS value UNION ALL SELECT 45`)
			require.NoError(t, err)
			records, err := pgx.CollectRows(rows, pgx.RowToMap)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"value": int32(44)}, {"value": int32(45)}}, records)
		})
		t.Run("command tag", func(t *testing.T) {
			tag, err := view.Exec(ctx, `SELECT 1`)
			require.NoError(t, err)
			require.EqualValues(t, 1, tag.RowsAffected())
			_, raw := any(tag).(interface{ Conn() *pgx.Conn })
			require.False(t, raw)
			_, sql := any(tag).(interface {
				Begin(context.Context) (pgx.Tx, error)
			})
			require.False(t, sql)
		})
		return nil
	}))
}

func TestViewDataOnlyQueryOptionsPreserveOrdinaryArguments(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	ctx := provisioningFixtureContext(t, NewStore(source, deploymentconfig.DefaultCorePolicy()))
	require.NoError(t, source.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
		tag, err := view.Exec(ctx, `SELECT $1::int`, pgx.QueryExecModeExec, 47)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		for _, option := range []any{pgx.QueryExecModeExec, pgx.QueryResultFormats{pgx.BinaryFormatCode}, pgx.QueryResultFormatsByOID{pgtype.Int4OID: pgx.BinaryFormatCode}} {
			var value int
			require.NoError(t, view.QueryRow(ctx, `SELECT $1::int`, option, 47).Scan(&value))
			require.Equal(t, 47, value)
			rows, err := view.Query(ctx, `SELECT $1::int`, option, 48)
			require.NoError(t, err)
			require.True(t, rows.Next())
			require.NoError(t, rows.Scan(&value))
			require.Equal(t, 48, value)
			require.False(t, rows.Next())
			require.NoError(t, rows.Err())
			rows.Close()
		}
		var sum int
		require.NoError(t, view.QueryRow(ctx, `SELECT $1::int+$2::int`, 1, 2).Scan(&sum))
		require.Equal(t, 3, sum)
		return nil
	}))
}
