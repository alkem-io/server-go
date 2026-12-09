package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/postgres/generated"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
)

// TokenRepository implements port.TokenRepository using PostgreSQL.
type TokenRepository struct {
	db generated.DBTX
}

// NewTokenRepository creates a new TokenRepository.
func NewTokenRepository(db generated.DBTX) *TokenRepository {
	return &TokenRepository{db: db}
}

// Create stores a new access token.
func (r *TokenRepository) Create(ctx context.Context, token *model.AccessToken) error {
	q := generated.New(r.db)
	return q.InsertToken(ctx, generated.InsertTokenParams{
		ID:          uuidToPgtype(token.ID),
		Token:       token.Token,
		FileID:      token.FileID,
		ActorID:     token.ActorID,
		ActorName:   token.ActorName,
		Permissions: token.Permissions,
		ExpiresAt:   timestamptzFromTime(token.ExpiresAt),
		CreatedAt:   timestamptzFromTime(token.CreatedAt),
	})
}

// FindByToken retrieves a token by its opaque value. Returns nil if not found.
func (r *TokenRepository) FindByToken(ctx context.Context, tokenValue string) (*model.AccessToken, error) {
	q := generated.New(r.db)
	row, err := q.FindByToken(ctx, tokenValue)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &model.AccessToken{
		ID:          pgTypeToUUID(row.ID),
		Token:       row.Token,
		FileID:      row.FileID,
		ActorID:     row.ActorID,
		ActorName:   row.ActorName,
		Permissions: row.Permissions,
		ExpiresAt:   row.ExpiresAt.Time,
		CreatedAt:   row.CreatedAt.Time,
	}, nil
}

// DeleteByID removes a token by its UUID.
func (r *TokenRepository) DeleteByID(ctx context.Context, id string) error {
	q := generated.New(r.db)
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	return q.DeleteTokenByID(ctx, uid)
}

// DeleteExpired removes all expired tokens and returns the count deleted.
func (r *TokenRepository) DeleteExpired(ctx context.Context) (int64, error) {
	q := generated.New(r.db)
	return q.DeleteExpiredTokens(ctx)
}
