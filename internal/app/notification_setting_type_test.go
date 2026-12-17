package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/kind"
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

type actorWriteRefused struct {
	settingTargetRepository
	audit.Repository
	outcomes []audit.Outcome
}

func (r *actorWriteRefused) WithSettings(ctx context.Context, apply func(context.Context, SettingsTx) error) error {
	return apply(ctx, r)
}
func (r *actorWriteRefused) EvaluateAuthorization(_ context.Context, demands []AuthorizationDemand, _ bool) ([]AuthorizationDecision, error) {
	decisions := make([]AuthorizationDecision, len(demands))
	for i, d := range demands {
		decisions[i] = AuthorizationDecision{Target: d.Target, Privilege: d.Privilege, Allowed: true}
	}
	return decisions, nil
}
func (r *actorWriteRefused) Audit() audit.Repository { return r }
func (r *actorWriteRefused) AuthorisingRole(context.Context, *uuid.UUID, ...string) (audit.InitiatorRole, error) {
	return "", nil
}
func (r *actorWriteRefused) Append(_ context.Context, entry *audit.Write) error {
	r.outcomes = append(r.outcomes, entry.Outcome)
	return nil
}
func (r *actorWriteRefused) Enqueue(context.Context, []kind.OutboxEvent) error { return nil }
func (r *actorWriteRefused) UpdateActor(context.Context, UpdateActorInput) error {
	return domain.ErrForbidden
}

// A mixed update whose actor write is refused after the marker's own check passed records no marker refusal (#304).
func TestServiceProfileRefusalAuditOnlyForTheMarkerCheck(t *testing.T) {
	repo := &actorWriteRefused{settingTargetRepository: settingTargetRepository{allowed: []AuthorizationEntityType{"user"}, target: "user"}}
	actor := uuid.MustParse("10000000-0000-0000-0000-000000000002")
	ctx := WithActor(context.Background(), ActorContext{Requester: actor, Effective: actor})
	err := (&SettingsService{Tx: repo}).serviceProfile(ctx, actor, json.RawMessage(`true`), &UpdateActorInput{ID: actor})
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Equal(t, []audit.Outcome{audit.OutcomeCommitted}, repo.outcomes, "the fixture keeps the rolled-back entry; no refusal follows")
}
