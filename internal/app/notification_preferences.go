package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type NotificationPurpose struct {
	ID       uuid.UUID
	Name     string
	Channels []string        `json:"channels"`
	Locked   []string        `json:"locked"`
	Defaults map[string]bool `json:"defaults"`
}

type NotificationPreference struct {
	PurposeID uuid.UUID `json:"purpose_id"`
	InApp     bool      `json:"in_app"`
	Email     bool      `json:"email"`
	Push      bool      `json:"push"`
}

func (p NotificationPurpose) EffectiveChannels(override map[string]*bool) map[string]any {
	values := make(map[string]any, len(p.Channels))
	for _, channel := range p.Channels {
		if slices.Contains(p.Locked, channel) {
			continue
		}
		values[channel] = p.ChannelEnabled(channel, override[channel])
	}
	return values
}

func (p NotificationPurpose) ChannelEnabled(channel string, override *bool) bool {
	if override != nil && !slices.Contains(p.Locked, channel) {
		return *override
	}
	return p.Defaults[channel]
}

func setNotificationPreferences(ctx context.Context, tx SettingsTx, id uuid.UUID, value json.RawMessage) error {
	if err := requireDemands(ctx, tx, id, privilegeUpdate); err != nil {
		return err
	}
	var choices map[string]map[string]*bool
	if len(value) > 0 && json.Unmarshal(value, &choices) != nil {
		return domain.ErrInvalid
	}
	return tx.ReplaceNotificationPreferences(ctx, id, func(purposes []NotificationPurpose) ([]NotificationPreference, error) {
		byName := make(map[string]NotificationPurpose, len(purposes))
		for _, purpose := range purposes {
			byName[purpose.Name] = purpose
		}
		overrides := make([]NotificationPreference, 0, len(choices))
		for name, channels := range choices {
			purpose, ok := byName[name]
			if !ok || channels == nil {
				return nil, fmt.Errorf("notification purpose %q: %w", name, domain.ErrInvalid)
			}
			preference := NotificationPreference{PurposeID: purpose.ID, InApp: purpose.Defaults["inapp"], Email: purpose.Defaults["email"], Push: purpose.Defaults["push"]}
			values := map[string]*bool{"inapp": &preference.InApp, "email": &preference.Email, "push": &preference.Push}
			differs := false
			for channel, choice := range channels {
				current := values[channel]
				if current == nil || choice == nil || !slices.Contains(purpose.Channels, channel) {
					return nil, fmt.Errorf("notification channel %q for %q: %w", channel, name, domain.ErrInvalid)
				}
				if *choice != *current {
					if slices.Contains(purpose.Locked, channel) {
						return nil, fmt.Errorf("locked notification channel %q for %q: %w", channel, name, domain.ErrInvalid)
					}
					*current = *choice
					differs = true
				}
			}
			if differs {
				overrides = append(overrides, preference)
			}
		}
		return overrides, nil
	})
}
