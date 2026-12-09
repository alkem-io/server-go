package etl_test

import (
	"context"
	_ "embed"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

//go:embed e2-mint.sql
var mintSQL string

func mintFixture(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	ctx := context.Background()
	url := config.IntegrationDatabaseURL()
	require.NotEmpty(t, url, "DATABASE_URL is required for the E2 mint witness")
	configuration, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	conn, err := pgx.ConnectConfig(ctx, configuration.ConnConfig)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close(ctx)) })
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tx.Rollback(ctx)) })
	_, err = tx.Exec(ctx, "CREATE SCHEMA etl;"+mintSQL)
	require.NoError(t, err)
	return ctx, tx
}

func mintError(t *testing.T, ctx context.Context, tx pgx.Tx, statement, code string) {
	t.Helper()
	_, err := tx.Exec(ctx, "SAVEPOINT refused_mint")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, statement)
	var pgerr *pgconn.PgError
	require.ErrorAs(t, err, &pgerr)
	require.Equal(t, code, pgerr.Code)
	_, err = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT refused_mint")
	require.NoError(t, err)
}

func mintEvents(t *testing.T, ctx context.Context, tx pgx.Tx) uuid.UUID {
	t.Helper()
	var importRunID uuid.UUID
	err := tx.QueryRow(ctx, "SELECT etl.mint_event_ids()").Scan(&importRunID)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), importRunID.Version())
	return importRunID
}

func TestE2MintPreservesLegacyReplacementOrder(t *testing.T) {
	ctx, tx := mintFixture(t)
	// Deliberately reverse the same-timestamp pair. C order puts lowercase a after Z.
	_, err := tx.Exec(ctx, `INSERT INTO etl.legacy_event VALUES
	  ('$a-edit:legacy.example',1700000000000),
	  ('$Z-edit:legacy.example',1700000000000),
	  ('$z-older-edit:legacy.example',1699999999999)`)
	require.NoError(t, err)
	firstRunID := mintEvents(t, ctx, tx)
	_, err = tx.Exec(ctx, `CREATE TEMP TABLE message AS
	    SELECT message_id AS id,origin_server_ts FROM etl.event_crosswalk;`)
	require.NoError(t, err)
	var legacyWinner string
	var nativeWinner uuid.UUID
	err = tx.QueryRow(ctx, `SELECT event_id FROM etl.legacy_event
	  ORDER BY origin_server_ts DESC,event_id COLLATE "C" DESC LIMIT 1`).Scan(&legacyWinner)
	require.NoError(t, err)
	require.Equal(t, "$a-edit:legacy.example", legacyWinner)
	// Native selection reads only (timestamp, UUID), with no legacy ID column.
	err = tx.QueryRow(ctx, `SELECT id FROM message
	  ORDER BY origin_server_ts DESC,id DESC LIMIT 1`).Scan(&nativeWinner)
	require.NoError(t, err)
	var expectedID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT message_id FROM etl.event_crosswalk
	  WHERE legacy_event_id=$1`, legacyWinner).Scan(&expectedID)
	require.NoError(t, err)
	require.Equal(t, expectedID, nativeWinner)

	var originalIDs, replayIDs []uuid.UUID
	const crosswalkIDsQuery = `SELECT array_agg(message_id ORDER BY legacy_event_id COLLATE "C")
	  FROM etl.event_crosswalk`
	require.NoError(t, tx.QueryRow(ctx, crosswalkIDsQuery).Scan(&originalIDs))
	replayRunID := mintEvents(t, ctx, tx)
	require.NotEqual(t, firstRunID, replayRunID, "each E2 run has its own import retry namespace")
	require.NoError(t, tx.QueryRow(ctx, crosswalkIDsQuery).Scan(&replayIDs))
	require.Equal(t, originalIDs, replayIDs)
}

func TestE2MintChecksEveryAllocatedID(t *testing.T) {
	ctx, tx := mintFixture(t)
	_, err := tx.Exec(ctx, `INSERT INTO etl.legacy_event
	  SELECT '$fixture-'||n,1700000000000+n%2 FROM generate_series(1,1024) n ORDER BY n DESC`)
	require.NoError(t, err)
	mintEvents(t, ctx, tx)
	var count, increasing int
	err = tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE previous_id IS NULL OR message_id>previous_id)
	  FROM (SELECT message_id,lag(message_id) OVER(ORDER BY origin_server_ts,legacy_event_id COLLATE "C") previous_id
	        FROM etl.event_crosswalk) ordered`).Scan(&count, &increasing)
	require.NoError(t, err)
	require.Equal(t, 1024, count)
	require.Equal(t, count, increasing)
}

func TestE2MintRefusesCrosswalkReordering(t *testing.T) {
	ctx, tx := mintFixture(t)
	_, err := tx.Exec(ctx, `INSERT INTO etl.legacy_event VALUES('$z-edit',1700000000000)`)
	require.NoError(t, err)
	mintEvents(t, ctx, tx)
	mintError(t, ctx, tx, `INSERT INTO etl.legacy_event VALUES('$a-edit',1700000000000);
	  SELECT etl.mint_event_ids()`, "22023")
	mintError(t, ctx, tx, `UPDATE etl.legacy_event SET origin_server_ts=origin_server_ts+1;
	  SELECT etl.mint_event_ids()`, "22023")
	mintError(t, ctx, tx, `INSERT INTO etl.event_crosswalk VALUES('$invalid',0,uuidv4())`, "23514")
	var count int
	require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM etl.event_crosswalk").Scan(&count))
	require.Equal(t, 1, count, "refused replays must not add or rewrite import identities")
}
