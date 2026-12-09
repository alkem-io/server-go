package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func seedGuestOfferAsset(t *testing.T, pool *pgxpool.Pool, guest offerSignupGuest) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var bucket uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, guest.board).Scan(&bucket))
	files := fileFixture{pool: pool}
	file := files.upload(t, bucket, guest.actor, "image/png", 64, 64)
	_, err := pool.Exec(ctx, `UPDATE file SET attachment_state='attached',owner_entity_id=$1 WHERE id=$2`, guest.board, file)
	require.NoError(t, err)
	assertGuestOfferAssetAuthors(t, pool, guest.board, file, guest.actor)
	return file
}

func assertGuestOfferAssetAuthors(t *testing.T, pool *pgxpool.Pool, board, file, actor uuid.UUID) {
	t.Helper()
	var uploader uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT created_by FROM file WHERE owner_entity_id=$1 AND id=$2`, board, file).Scan(&uploader))
	require.Equal(t, actor, uploader, "the whiteboard asset preserves its uploader attribution on the admitted actor")
}
