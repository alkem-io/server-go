package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrSecondFactorRequired = errors.New("second factor required")

type SecondFactorSetting struct {
	Platform        bool
	Value           json.RawMessage
	DefaultRequired bool
}

type SecondFactorRequirement struct {
	Deadline        *time.Time
	Satisfied       bool
	SecondWayNeeded bool
}

func (r SecondFactorRequirement) RefusedAt(now time.Time) bool {
	return r.Deadline != nil && !now.Before(*r.Deadline) && (!r.Satisfied || r.SecondWayNeeded)
}

func secondWayNeeded(proof SessionInfo) bool {
	return proof.AAL2 && proof.SecondFactorWays != nil && *proof.SecondFactorWays < 2
}

func (r *ActorResolver) SecondFactorRequirement(ctx context.Context, actor ActorContext, verifyBinding bool) (SecondFactorRequirement, error) {
	if !actor.Authentication.Authenticated || actor.KratosID == uuid.Nil {
		return SecondFactorRequirement{}, nil
	}
	var settings []SecondFactorSetting
	var err error
	if verifyBinding {
		settings, err = r.Actors.AdmitActor(WithActor(ctx, actor), actor.Requester, &actor.KratosID, true)
	} else {
		settings, err = r.Actors.ReadSecondFactorSettings(ctx, actor.Requester)
	}
	if err != nil {
		return SecondFactorRequirement{}, err
	}
	return evaluateSecondFactor(settings, actor.Authentication)
}

func evaluateSecondFactor(settings []SecondFactorSetting, proof SessionInfo) (SecondFactorRequirement, error) {
	result := SecondFactorRequirement{Satisfied: proof.AAL2, SecondWayNeeded: secondWayNeeded(proof)}
	epoch := time.Unix(0, 0).UTC()
	for _, setting := range settings {
		var value struct {
			Security struct {
				Required      *bool      `json:"second_factor_required"`
				Since         *time.Time `json:"second_factor_required_since"`
				Platform      *bool      `json:"second_factor_required_for_platform_roles"`
				PlatformSince *time.Time `json:"second_factor_required_for_platform_roles_since"`
			} `json:"security"`
		}
		if len(setting.Value) != 0 {
			if err := json.Unmarshal(setting.Value, &value); err != nil {
				return SecondFactorRequirement{}, domain.ErrUnavailable
			}
		}
		enabled, since := cmp.Or(value.Security.Required, &setting.DefaultRequired), value.Security.Since
		if setting.Platform {
			enabled, since = value.Security.Platform, value.Security.PlatformSince
		}
		if enabled == nil || !*enabled {
			continue
		}
		deadline := cmp.Or(since, &epoch).Add(14 * 24 * time.Hour)
		if result.Deadline == nil || deadline.Before(*result.Deadline) {
			result.Deadline = &deadline
		}
	}
	return result, nil
}
