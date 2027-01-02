package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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

type NotificationPreferencePatch struct {
	Channels map[string]bool `json:"channels"`
	Defaults map[string]bool `json:"defaults"`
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

// ChannelEnabled is whether the purpose sends on the channel. A channel the purpose no longer has sends nothing, whatever
// an earlier preference chose, so a digest window opened before it was removed ends empty (chat push digests, #450).
func (p NotificationPurpose) ChannelEnabled(channel string, override *bool) bool {
	if !slices.Contains(p.Channels, channel) {
		return false
	}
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
	return tx.PatchNotificationPreferences(ctx, id, slices.Collect(maps.Keys(choices)), func(purposes []NotificationPurpose) (map[uuid.UUID]NotificationPreferencePatch, error) {
		byName := make(map[string]NotificationPurpose, len(purposes))
		for _, purpose := range purposes {
			byName[purpose.Name] = purpose
		}
		patch := make(map[uuid.UUID]NotificationPreferencePatch, len(choices))
		for name, channels := range choices {
			purpose, ok := byName[name]
			if !ok || channels == nil {
				return nil, fmt.Errorf("notification purpose %q: %w", name, domain.ErrInvalid)
			}
			edits := make(map[string]bool, len(channels))
			for channel, choice := range channels {
				if choice == nil || !slices.Contains(purpose.Channels, channel) {
					return nil, fmt.Errorf("notification channel %q for %q: %w", channel, name, domain.ErrInvalid)
				}
				if slices.Contains(purpose.Locked, channel) {
					if *choice != purpose.Defaults[channel] {
						return nil, fmt.Errorf("locked notification channel %q for %q: %w", channel, name, domain.ErrInvalid)
					}
					continue
				}
				edits[channel] = *choice
			}
			if len(edits) > 0 {
				patch[purpose.ID] = NotificationPreferencePatch{Channels: edits, Defaults: purpose.Defaults}
			}
		}
		return patch, nil
	})
}
