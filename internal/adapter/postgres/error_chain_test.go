package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestWriteBoundaryPreservesDeviceBindingRefusal(t *testing.T) {
	t.Parallel()
	pool := poolWithBound(t, ampleBound)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	for _, wrapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrapped=%t", wrapped), func(t *testing.T) {
			var original *pgconn.PgError
			err := store.WithTx(sweeperServiceContext(t, pool), func(ctx context.Context, port app.Transaction) error {
				_, err := port.(*transaction).db.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'device binding refused' USING ERRCODE='AKX06'; END $$`)
				require.ErrorAs(t, err, &original)
				if wrapped {
					return fmt.Errorf("native message: %w: %w", domain.ErrForbidden, err)
				}
				return err
			})
			require.ErrorIs(t, err, domain.ErrForbidden)
			require.NotErrorIs(t, err, domain.ErrInvalid)
			var retained *pgconn.PgError
			require.ErrorAs(t, err, &retained)
			require.Same(t, original, retained)
			require.Equal(t, "AKX06", retained.SQLState())
		})
	}
}

func TestReadBoundaryPreservesDeviceBindingRefusal(t *testing.T) {
	t.Parallel()
	store := NewStore(pgscope.New(poolWithBound(t, ampleBound)), deploymentconfig.DefaultCorePolicy())
	var original *pgconn.PgError
	err := store.WithReadTransactionOptions(app.WithActor(context.Background(), app.ActorContext{Anonymous: true}), pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, scoped *BoundStore) error {
		_, err := scoped.db.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'device binding refused' USING ERRCODE='AKX06'; END $$`)
		require.ErrorAs(t, err, &original)
		return fmt.Errorf("native snapshot: %w: %w", domain.ErrForbidden, err)
	})
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.NotErrorIs(t, err, domain.ErrInvalid)
	var retained *pgconn.PgError
	require.ErrorAs(t, err, &retained)
	require.Same(t, original, retained)
	require.Equal(t, "AKX06", retained.SQLState())
}

func TestMappedErrorsRetainTheirOriginalChain(t *testing.T) {
	t.Parallel()
	for code, sentinel := range map[string]error{
		"22003": domain.ErrInvalid,
		"22021": domain.ErrInvalid,
		"22P05": domain.ErrInvalid,
		"25P04": domain.ErrUnavailable,
		"23502": domain.ErrInvalid,
		"23514": domain.ErrInvalid,
		"23505": domain.ErrConflict,
		"23503": domain.ErrNotFound,
		"AKN01": domain.ErrNotFound,
		"AKN03": domain.ErrInvalid,
		"AKL01": domain.ErrForbidden,
		"AKL02": domain.ErrInvalid,
		"AKX06": domain.ErrForbidden,

		"AKV04": nil,
		"AKZ99": domain.ErrInvalid,
	} {
		t.Run(code, func(t *testing.T) {
			for _, wrapped := range []bool{false, true} {
				t.Run(fmt.Sprintf("wrapped=%t", wrapped), func(t *testing.T) {
					pgerr := &pgconn.PgError{Code: code, Message: "private database diagnostic"}
					var original error = pgerr
					if wrapped {
						original = fmt.Errorf("repository context: %w", pgerr)
					}
					mapped := mapErr(original)
					if sentinel == nil {
						require.NotErrorIs(t, mapped, domain.ErrInvalid)
						require.NotErrorIs(t, mapped, domain.ErrUnavailable)
					} else {
						require.ErrorIs(t, mapped, sentinel)
					}
					require.ErrorIs(t, mapped, original)
					var cause *pgconn.PgError
					require.ErrorAs(t, mapped, &cause)
					require.Same(t, pgerr, cause)
					require.Equal(t, code, cause.SQLState())
					require.Contains(t, mapped.Error(), original.Error())
				})
			}
		})
	}
	require.ErrorIs(t, mapErr(context.DeadlineExceeded), domain.ErrUnavailable)
	require.NotErrorIs(t, mapErr(errors.New("other")), domain.ErrUnavailable)
	original := fmt.Errorf("lookup context: %w", pgx.ErrNoRows)
	mapped := mapErr(original)
	require.ErrorIs(t, mapped, domain.ErrNotFound)
	require.ErrorIs(t, mapped, original)
}
