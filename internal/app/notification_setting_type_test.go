package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type settingTargetRepository struct {
	SettingsTx
	allowed []AuthorizationEntityType
	target  AuthorizationEntityType
	writes  int
}

func (r *settingTargetRepository) WithSettings(ctx context.Context, apply func(context.Context, SettingsTx) error) error {
	return apply(ctx, r)
}

func (r *settingTargetRepository) GetSettingType(context.Context, string, string) (SettingType, bool, error) {
	return SettingType{Etype: r.allowed}, true, nil
}

func (r *settingTargetRepository) SettingTargetType(context.Context, uuid.UUID) (AuthorizationEntityType, error) {
	return r.target, nil
}

func (r *settingTargetRepository) FactSettings(context.Context, uuid.UUID, string) (map[string]json.RawMessage, error) {
	return nil, nil
}

func (r *settingTargetRepository) SetEntitySetting(context.Context, uuid.UUID, uuid.UUID, json.RawMessage, *uuid.UUID) (json.RawMessage, error) {
	r.writes++
	return nil, nil
}

func TestNewAuthzSettingTargetTypes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed []AuthorizationEntityType
		target  AuthorizationEntityType
		admit   bool
	}{
		{"matching", []AuthorizationEntityType{"user"}, "user", true},
		{"matching-later", []AuthorizationEntityType{"user", "organization"}, "organization", true},
		{"mismatch", []AuthorizationEntityType{"user"}, "organization", false},
		{"nil-unrestricted", nil, "organization", true},
		{"empty-unrestricted", []AuthorizationEntityType{}, "organization", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &settingTargetRepository{allowed: tc.allowed, target: tc.target}
			service := &SettingsService{Tx: repo}
			actor := uuid.MustParse("10000000-0000-0000-0000-000000000001")
			ctx := WithActor(context.Background(), ActorContext{Requester: actor, Effective: actor})
			id, err := service.SetSetting(ctx, actor, "core", "fixture_setting", json.RawMessage(`{"enabled":false}`))
			if !tc.admit {
				require.ErrorIs(t, err, domain.ErrInvalid)
				require.Zero(t, repo.writes)
				return
			}
			require.NoError(t, err)
			require.Equal(t, actor, id)
			require.Equal(t, 1, repo.writes)
		})
	}
}
