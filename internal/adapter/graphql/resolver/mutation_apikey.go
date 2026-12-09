package resolver

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) MintAPIKey(ctx context.Context, input model.MintKeyInput) (*model.MintedKey, error) {
	key, plaintext, err := r.Svc.APIKeys.Mint(ctx, app.APIKeyInput(input))
	if err != nil {
		return nil, err
	}
	result := apiKeyModel(key)
	return &model.MintedKey{Key: &result, Plaintext: plaintext}, nil
}

func (r *mutationResolver) RevokeAPIKey(ctx context.Context, id uuid.UUID) (*model.APIKey, error) {
	key, err := r.Svc.APIKeys.Revoke(ctx, id)
	if err != nil {
		return nil, err
	}
	result := apiKeyModel(key)
	return &result, nil
}

func (r *viewerResolver) APIKeys(ctx context.Context, viewer *model.Viewer) ([]model.APIKey, error) {
	if app.ActorFrom(ctx).Anonymous {
		return []model.APIKey{}, nil
	}
	return r.apiKeys(ctx, viewer.ID)
}

func (r *userResolver) APIKeys(ctx context.Context, user *model.User) ([]model.APIKey, error) {
	if user.Header == nil || !user.Header.CanReadField("apiKeys") {
		return nil, domain.ErrNotFound
	}
	return r.apiKeys(ctx, user.ID)
}

func (r *Resolver) apiKeys(ctx context.Context, actor uuid.UUID) ([]model.APIKey, error) {
	stored, err := r.Svc.APIKeys.List(ctx, actor)
	keys := make([]model.APIKey, len(stored))
	for index, key := range stored {
		keys[index] = apiKeyModel(key)
	}
	return keys, err
}

func apiKeyModel(key app.APIKey) model.APIKey {
	status := model.APIKeyStatusActive
	switch {
	case key.RevokedAt != nil:
		status = model.APIKeyStatusRevoked
	case key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now()):
		status = model.APIKeyStatusExpired
	}
	var address *string
	if key.UsedFrom != nil {
		text := key.UsedFrom.String()
		address = &text
	}
	return model.APIKey{ID: key.ID, Name: key.Name, Description: key.Description, Scopes: key.Scopes, Status: status, CreatedAt: key.CreatedAt,
		ExpiresAt: key.ExpiresAt, RevokedAt: key.RevokedAt, LastUsedAt: key.UsedAt, LastUsedFromIP: address}
}
