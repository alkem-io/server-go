package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func beginWriteActorTx(t *testing.T, begin func() (pgx.Tx, error)) pgx.Tx {
	t.Helper()
	tx, err := begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func TestWriteActorRejectsWrongIsolationAndInvalidIdentity(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	for _, tc := range []struct {
		isolation pgx.TxIsoLevel
		actor     uuid.UUID
		want      error
	}{
		{pgx.RepeatableRead, entity.AnonymousActorID, &pgconn.PgError{Code: "AKF05"}},
		{pgx.ReadCommitted, uuid.New(), &pgconn.PgError{Code: "AKF05"}},
		{pgx.ReadCommitted, uuid.Nil, app.ErrActorUnbound},
	} {
		tx := beginWriteActorTx(t, func() (pgx.Tx, error) {
			return pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: tc.isolation})
		})
		entry := app.WithActor(ctx, app.ActorContext{Requester: tc.actor, Effective: tc.actor})
		if tc.actor == entity.AnonymousActorID {
			entry = app.WithActor(ctx, app.ActorContext{Anonymous: true})
		}
		var expected *pgconn.PgError
		if errors.As(tc.want, &expected) {
			var cause *pgconn.PgError
			require.ErrorAs(t, bindFixtureWriter(entry, tx, tc.actor), &cause)
			require.Equal(t, expected.Code, cause.Code)
		} else {
			require.ErrorIs(t, bindFixtureWriter(entry, tx, tc.actor), tc.want)
		}
		require.NoError(t, tx.Rollback(ctx))
	}
	tx := beginWriteActorTx(t, func() (pgx.Tx, error) {
		return pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	canceled = app.WithActor(canceled, app.ActorContext{Anonymous: true})
	require.ErrorIs(t, bindFixtureWriter(canceled, tx, entity.AnonymousActorID), context.Canceled)
	require.NoError(t, tx.Rollback(ctx))
}
