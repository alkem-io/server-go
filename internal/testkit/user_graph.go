package testkit

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/domain/user"
)

// SeedUserGraph constructs physical fixture rows through the retained SQL factory.
func SeedUserGraph(ctx context.Context, pool *pgxpool.Pool, u *user.User, displayName string) (uuid.UUID, error) {
	err := pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,$2,$3,$4,$5)->>'user_id')::uuid`,
		u.Email, u.FirstName, u.LastName, displayName, u.KratosIdentityID).Scan(&u.ID)
	return u.ID, err
}
