package postgres

import (
	"context"
	"net/netip"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) WithAPIKey(ctx context.Context, work func(context.Context, app.APIKeyTx) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return work(ctx, &transaction{BoundStore: bound})
	})
}

func apiKeyMetadata(row sqlc.ListAPIKeysRow) app.APIKey {
	return app.APIKey{ID: row.ID, Actor: row.ActorID, Name: row.Name, Description: row.Description,
		Scopes: row.Scopes, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, RevokedAt: row.RevokedAt,
		UsedAt: row.LastUsedAt, UsedFrom: row.LastUsedFromIp}
}

func (t *transaction) APIKeyCapacity(ctx context.Context, actor uuid.UUID) (int64, int64, error) {
	row, err := t.q.APIKeyCapacity(ctx, actor)
	return int64(row.Cap), row.ActiveCount, mapErr(err)
}

func (t *transaction) InsertAPIKey(ctx context.Context, in app.APIKeyInput, hash [32]byte) (app.APIKey, error) {
	row, err := t.q.InsertAPIKey(ctx, sqlc.InsertAPIKeyParams{Actor: in.Actor, Name: in.Name, Description: in.Description,
		Scopes: in.Scopes, ExpiresAt: in.ExpiresAt, Hash: hash[:]})
	return apiKeyMetadata(sqlc.ListAPIKeysRow(row)), mapErr(err)
}

func (t *transaction) APIKey(ctx context.Context, id uuid.UUID) (app.APIKey, error) {
	row, err := t.q.APIKey(ctx, id)
	return apiKeyMetadata(sqlc.ListAPIKeysRow(row)), mapErr(err)
}

func (s *Store) ListAPIKeys(ctx context.Context, actor uuid.UUID) ([]app.APIKey, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.APIKey, error) {
		rows, err := bound.q.ListAPIKeys(ctx, actor)
		keys := make([]app.APIKey, len(rows))
		for i, row := range rows {
			keys[i] = apiKeyMetadata(row)
		}
		return keys, mapErr(err)
	})
}

func (t *transaction) RevokeAPIKey(ctx context.Context, id, actor uuid.UUID) (app.APIKey, error) {
	row, err := t.q.RevokeAPIKey(ctx, sqlc.RevokeAPIKeyParams{ID: id, RevokedBy: actor})
	return apiKeyMetadata(sqlc.ListAPIKeysRow(row)), mapErr(err)
}

func (s *Store) LookupLiveAPIKey(ctx context.Context, hash [32]byte) (app.LiveAPIKey, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.LiveAPIKey, error) {
		row, err := bound.q.LiveAPIKey(ctx, hash[:])
		return app.LiveAPIKey{ID: row.ID, Actor: row.ActorID, Scopes: row.Scopes}, mapErr(err)
	})
}

func (t *transaction) MarkAPIKeyUsed(ctx context.Context, id uuid.UUID, ip *netip.Addr) error {
	n, err := t.q.MarkAPIKeyUsed(ctx, sqlc.MarkAPIKeyUsedParams{ID: id, Ip: ip})
	if err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return mapErr(err)
}
