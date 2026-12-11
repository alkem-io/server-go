package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

const PlatformSettingsChanged = "platform.settings.changed.v1"

var wellKnownMarkers = []string{"CHAT_GUIDANCE", "STEWARD_OWNERSHIP_EXPERT"}

type WellKnownVirtualContributor struct {
	Marker string
	Actor  uuid.UUID
}

func (s *SettingsService) SetPlatformLists(ctx context.Context, raw json.RawMessage) error {
	if err := writer(ctx); err != nil {
		return err
	}
	return s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		const namespace, name = "core", "platform_settings"
		setting, err := admitDeclaredSetting(ctx, tx, entity.PlatformID, namespace, name, false)
		if err != nil {
			return err
		}
		normalized, err := tx.Schemas().Normalize(namespace, name, raw)
		if err != nil {
			return fmt.Errorf("platform settings: %w: %w", domain.ErrInvalid, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(normalized, &fields); err != nil || len(fields) == 0 {
			return domain.ErrInvalid
		}
		for _, key := range tx.Schemas().ReadOnly(namespace, name) {
			if _, readOnly := fields[key]; readOnly {
				return fmt.Errorf("setting %s is system-owned: %w", key, domain.ErrInvalid)
			}
		}
		if list, changed := fields["notificationEmailBlacklist"]; changed {
			current, err := tx.StoredSetting(ctx, entity.PlatformID, setting.ID)
			if err != nil {
				return err
			}
			fields["notificationEmailBlacklist"], err = normalizeBlacklist(current, list)
			if err != nil {
				return err
			}
		}
		patch, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		if err := tx.PatchPlatformSettings(ctx, setting.ID, VerdictActor(ctx), patch); err != nil {
			return err
		}
		return recordPlatformSettingsChange(ctx, tx, "platform_settings")
	})
}

func normalizeBlacklist(current, input json.RawMessage) (json.RawMessage, error) {
	var old struct{ NotificationEmailBlacklist []string }
	if err := json.Unmarshal(current, &old); err != nil {
		return nil, err
	}
	var next []string
	if err := json.Unmarshal(input, &next); err != nil {
		return nil, fmt.Errorf("email blacklist: %w", domain.ErrInvalid)
	}
	for i, entry := range next {
		next[i] = strings.ToLower(entry)
		if slices.Contains(next[:i], next[i]) {
			return nil, fmt.Errorf("duplicate email blacklist entry: %w", domain.ErrInvalid)
		}
		if slices.ContainsFunc(old.NotificationEmailBlacklist, func(old string) bool { return strings.EqualFold(old, entry) }) {
			continue
		}
		address, err := mail.ParseAddress(entry)
		if err != nil || address.Address != entry || strings.ContainsAny(entry, "*?\r\n") {
			return nil, fmt.Errorf("invalid email blacklist entry: %w", domain.ErrInvalid)
		}
	}
	return json.Marshal(next)
}

func (s *SettingsService) SetWellKnownVirtualContributor(ctx context.Context, marker string, actor uuid.UUID) ([]WellKnownVirtualContributor, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	if !slices.Contains(wellKnownMarkers, marker) {
		return nil, domain.ErrInvalid
	}
	var mappings []WellKnownVirtualContributor
	err := s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegePlatformSettingsAdmin())
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		mappings, err = tx.SetWellKnownVirtualContributor(ctx, marker, actor, wellKnownMarkers)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"marker": marker, "actor": actor})
		if err != nil {
			return err
		}
		return recordPlatformSettingsChange(ctx, tx, "well_known_virtual_contributor", payload)
	})
	return mappings, err
}

func recordPlatformSettingsChange(ctx context.Context, tx SettingsTx, action string, details ...json.RawMessage) error {
	platform := entity.PlatformID
	entry := &audit.Write{Category: "platform_configuration", Action: action, InitiatorRole: audit.InitiatorPlatformAdmin,
		SubjectID: &platform, Outcome: audit.OutcomeConfigurationChanged}
	if len(details) != 0 {
		entry.Payload = details[0]
	}
	if err := tx.Audit().Append(ctx, entry); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"refs": map[string][]uuid.UUID{"subjects": {platform}}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: PlatformSettingsChanged, AggregateID: platform, Payload: payload}})
}
