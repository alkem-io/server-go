package main

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratoscapture"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestCaptureSource(t *testing.T) {
	ctx := context.Background()
	db, _ := kratosFixture(t)
	dsn := db.Config().ConnString()
	t.Setenv("KRATOS_DATABASE_URL", dsn)
	require.NoError(t, run(ctx, []string{"install"}, io.Discard))
	source, err := kratoscapture.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close(ctx)) })
	installed, err := source.Check(ctx)
	require.NoError(t, err)
	require.False(t, installed.IsZero())

	t.Run("oldest notice first, ack deletes the identity's observed notices", func(t *testing.T) {
		a, b := uuid.New(), uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES($1,'default','{}',now(),now())`, a)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `UPDATE identities SET updated_at=now() WHERE id=$1`, a)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES($1,'default','{}',now(),now())`, b)
		require.NoError(t, err)
		wake, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		require.NoError(t, source.Wait(wake), "NOTIFY wakes a poller after committed source writes")
		first, err := source.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, first)
		require.Equal(t, a, first.IdentityID)
		require.Equal(t, "identities", first.Source)
		require.Equal(t, "INSERT", first.Op)
		require.False(t, first.ChangedAt.IsZero())
		require.Len(t, first.BatchIDs, 2, "the read covers both notices for the identity")
		require.Contains(t, first.BatchIDs, first.ID)
		again, err := source.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID)
		require.ElementsMatch(t, first.BatchIDs, again.BatchIDs, "a second read sees the same notices")
		_, err = db.Exec(ctx, `UPDATE identities SET updated_at=now() WHERE id=$1`, a)
		require.NoError(t, err)
		deleted, err := source.Ack(ctx, a, first.BatchIDs)
		require.NoError(t, err)
		require.EqualValues(t, 2, deleted, "notices written after the read stay")
		deleted, err = source.Ack(ctx, a, first.BatchIDs)
		require.NoError(t, err)
		require.Zero(t, deleted, "a duplicate ack deletes nothing")
		next, err := source.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, b, next.IdentityID)
		deleted, err = source.Ack(ctx, b, next.BatchIDs)
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
		later, err := source.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, a, later.IdentityID)
		require.Equal(t, "UPDATE", later.Op)
		_, err = source.Ack(ctx, a, later.BatchIDs)
		require.NoError(t, err)
		none, err := source.Next(ctx)
		require.NoError(t, err)
		require.Nil(t, none)
	})

	t.Run("a coalesced identity deletion remains visible behind an earlier notice", func(t *testing.T) {
		subject := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES($1,'default','{}',now(),now())`, subject)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `DELETE FROM identities WHERE id=$1`, subject)
		require.NoError(t, err)
		batch, err := source.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, batch)
		require.Equal(t, subject, batch.IdentityID)
		require.Equal(t, "INSERT", batch.Op)
		require.True(t, batch.IdentityDeleted)
		deleted, err := source.Ack(ctx, subject, batch.BatchIDs)
		require.NoError(t, err)
		require.EqualValues(t, 2, deleted)
	})

	t.Run("ack preserves a same-identity notice committed after the batch read", func(t *testing.T) {
		subject := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO identities(id,schema_id,traits,created_at,updated_at) VALUES($1,'default','{}',now(),now())`, subject)
		require.NoError(t, err)

		writer, err := pgx.Connect(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, writer.Close(ctx)) })
		txn, err := writer.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = txn.Rollback(ctx) }()
		_, err = txn.Exec(ctx, `INSERT INTO identity_verifiable_addresses(id,identity_id,status,via,verified,value,created_at,updated_at) VALUES(uuidv7(),$1,'pending','email',false,'delayed@example.test',now(),now())`, subject)
		require.NoError(t, err)
		var delayed int64
		require.NoError(t, txn.QueryRow(ctx, `SELECT id FROM kratos_outbox WHERE identity_id=$1 AND source='identity_verifiable_addresses'`, subject).Scan(&delayed))

		_, err = db.Exec(ctx, `UPDATE identities SET updated_at=clock_timestamp() WHERE id=$1`, subject)
		require.NoError(t, err)
		batch, err := source.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, batch)
		require.Equal(t, subject, batch.IdentityID)
		require.Less(t, batch.ID, delayed)
		require.Len(t, batch.BatchIDs, 2)
		require.NotContains(t, batch.BatchIDs, delayed)
		var latest int64
		require.NoError(t, db.QueryRow(ctx, `SELECT max(id) FROM kratos_outbox WHERE identity_id=$1`, subject).Scan(&latest))
		require.Less(t, delayed, latest)
		require.Contains(t, batch.BatchIDs, latest)
		require.NoError(t, txn.Commit(ctx))

		deleted, err := source.Ack(ctx, subject, batch.BatchIDs)
		require.NoError(t, err)
		require.EqualValues(t, 2, deleted, "acknowledge only the observed insert and update")
		next, err := source.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, next)
		require.Equal(t, delayed, next.ID)
		require.Equal(t, "identity_verifiable_addresses", next.Source)
		_, err = source.Ack(ctx, subject, next.BatchIDs)
		require.NoError(t, err)
	})

	t.Run("presence loss refuses startup and stops a running source", func(t *testing.T) {
		for _, declared := range shape.Sources {
			execSQL(t, db, "ALTER TABLE "+declared.Table+" DISABLE TRIGGER "+declared.Trigger)
			_, err := source.Check(ctx)
			require.ErrorContains(t, err, "capture is missing")
			refused, err := kratoscapture.Open(ctx, dsn)
			require.Error(t, err)
			require.Nil(t, refused)
			var output bytes.Buffer
			require.NoError(t, run(ctx, []string{"install"}, &output))
			require.Contains(t, output.String(), "repaired install")
			repaired, err := source.Check(ctx)
			require.NoError(t, err)
			require.True(t, repaired.After(installed), "repair advances the durable bootstrap signal")
			installed = repaired
		}
		execSQL(t, db, `DROP TRIGGER kratos_capture_identities ON identities`)
		_, err := source.Check(ctx)
		require.Error(t, err)
		require.NoError(t, run(ctx, []string{"install"}, io.Discard))
		execSQL(t, db, `UPDATE kratos_capture_state SET value='wrong' WHERE key='shape'`)
		_, err = source.Check(ctx)
		require.Error(t, err)
		require.NoError(t, run(ctx, []string{"verify"}, io.Discard))
		execSQL(t, db, `DROP TABLE kratos_outbox`)
		_, err = source.Check(ctx)
		require.Error(t, err)
		require.NoError(t, run(ctx, []string{"install"}, io.Discard))
		execSQL(t, db, `DROP TABLE kratos_capture_state`)
		_, err = source.Check(ctx)
		require.ErrorContains(t, err, "capture is missing or mismatched")
		require.NoError(t, run(ctx, []string{"install"}, io.Discard))
	})

	t.Run("invalid requests and canceled I/O fail closed", func(t *testing.T) {
		_, err := source.Ack(ctx, uuid.Nil, []int64{1})
		require.ErrorIs(t, err, domain.ErrInvalid)
		_, err = source.Ack(ctx, uuid.New(), nil)
		require.ErrorIs(t, err, domain.ErrInvalid)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = source.Next(canceled)
		require.Error(t, err)
		_, err = source.Ack(canceled, uuid.New(), []int64{1})
		require.Error(t, err)
		require.Error(t, source.Wait(canceled))
		_, err = source.Check(canceled)
		require.Error(t, err)
		for _, raw := range []string{"", "invalid"} {
			opened, err := kratoscapture.Open(ctx, raw)
			require.Error(t, err)
			require.Nil(t, opened)
		}
		opened, err := kratoscapture.Open(canceled, dsn)
		require.Error(t, err)
		require.Nil(t, opened)
	})
}
