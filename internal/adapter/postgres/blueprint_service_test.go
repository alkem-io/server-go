package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// userAccount holds the IDs returned by create_user_graph.
type userAccount struct {
	UserID    uuid.UUID `json:"user_id"`
	AccountID uuid.UUID `json:"account_id"`
}

// createTestUser creates a user and account in the caller's private database.
func createTestUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, handle, email string) userAccount {
	t.Helper()
	var raw []byte
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT create_user_graph($1,$2,$3,$4,$5)`, handle, email, "Test", "User", handle).Scan(&raw)
	}))
	var u userAccount
	require.NoError(t, json.Unmarshal(raw, &u))
	return u
}
