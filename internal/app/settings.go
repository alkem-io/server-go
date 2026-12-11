package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

type SettingType struct {
	ID             uuid.UUID
	WritePrivilege credential.Privilege
	InternalOnly   bool
	Etype          []AuthorizationEntityType
	HasSchema      bool
}

type SettingsTx interface {
	BoundAuthorization
	Schemas() *kind.Schemas
	GetSettingType(context.Context, string, string) (SettingType, bool, error)
	SettingTargetType(context.Context, uuid.UUID) (AuthorizationEntityType, error)
	StoredSetting(context.Context, uuid.UUID, uuid.UUID) (json.RawMessage, error)
	SetEntitySetting(context.Context, uuid.UUID, uuid.UUID, json.RawMessage, *uuid.UUID) error
	PatchPlatformSettings(context.Context, uuid.UUID, uuid.UUID, json.RawMessage) error
	SetWellKnownVirtualContributor(context.Context, string, uuid.UUID, []string) ([]WellKnownVirtualContributor, error)
	Enqueue(context.Context, []kind.OutboxEvent) error
	Audit() audit.Repository
	Credentials() credential.Repository
	FactSettings(context.Context, uuid.UUID, string) (map[string]json.RawMessage, error)
	PatchNotificationPreferences(context.Context, uuid.UUID, func([]NotificationPurpose) (map[uuid.UUID]NotificationPreferencePatch, error)) error
}

type SettingsTransactor interface {
	WithSettings(context.Context, func(context.Context, SettingsTx) error) error
}

type SettingsService struct{ Tx SettingsTransactor }

// SetSetting replaces a declared actor setting or the actor's notification overrides.
func (s *SettingsService) SetSetting(ctx context.Context, id uuid.UUID, namespace, name string, value json.RawMessage) (uuid.UUID, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, err
	}
	err := s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		if namespace == "core" && name == "notification_prefs" {
			return setNotificationPreferences(ctx, tx, id, value)
		}
		return writeDeclaredSetting(ctx, tx, id, namespace, name, value)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func admitDeclaredSetting(ctx context.Context, tx SettingsTx, id uuid.UUID, namespace, name string, requireVisibility bool) (SettingType, error) {
	st, ok, err := tx.GetSettingType(ctx, namespace, name)
	if err != nil {
		// Keep the target's visibility mask on a declaration error.
		if ok && requireVisibility {
			return st, cmp.Or(requireDemands(ctx, tx, id), err)
		}
		return st, err
	}
	author := VerdictActor(ctx)
	// Mask invisible targets even for unknown or internal-only settings.
	switch {
	case !ok, st.WritePrivilege == (credential.Privilege{}), st.InternalOnly:
		if id != author || st.InternalOnly {
			if err := requireDemands(ctx, tx, id); err != nil {
				return st, err
			}
			return st, domain.ErrForbidden
		}
		if !ok {
			return st, domain.ErrInvalid
		}
	case !requireVisibility:
		// The platform is a known singleton. Settings administration does not imply platform READ.
		allowed, err := tx.Credentials().HasPrivilege(ctx, author, id, st.WritePrivilege)
		if !allowed {
			return st, cmp.Or(err, domain.ErrForbidden)
		}
		return st, err
	default:
		if err := requireDemands(ctx, tx, id, st.WritePrivilege.String()); err != nil {
			return st, err
		}
	}
	etype, err := tx.SettingTargetType(ctx, id)
	if err == nil && len(st.Etype) > 0 && !slices.Contains(st.Etype, etype) {
		err = domain.ErrInvalid
	}
	return st, err
}

func writeDeclaredSetting(ctx context.Context, tx SettingsTx, id uuid.UUID, namespace, name string, value json.RawMessage) error {
	st, err := admitDeclaredSetting(ctx, tx, id, namespace, name, true)
	if err != nil {
		return err
	}
	author := VerdictActor(ctx)
	raw := value
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	submitted := raw
	if raw, err = splitFactSettings(ctx, tx, id, namespace, raw); err != nil {
		return err
	}
	if st.HasSchema {
		raw, err = normalizeSetting(ctx, tx, id, st.ID, namespace, name, submitted, raw)
		if err != nil {
			return err
		}
	}
	if namespace == "core" && (name == "user_settings" || name == "org_settings") {
		raw, err = tx.Schemas().Overrides(namespace, name, raw)
		if err != nil {
			return err
		}
	}
	return tx.SetEntitySetting(ctx, id, st.ID, raw, &author)
}

func normalizeSetting(ctx context.Context, tx SettingsTx, owner, attribute uuid.UUID, namespace, name string, submitted, raw json.RawMessage) (json.RawMessage, error) {
	schemas := tx.Schemas()
	normalized, err := schemas.Normalize(namespace, name, raw)
	if err != nil {
		return nil, fmt.Errorf("setting %s.%s: %w: %w", namespace, name, domain.ErrInvalid, err)
	}
	keys := schemas.ReadOnly(namespace, name)
	var proposed, result map[string]json.RawMessage
	if len(keys) == 0 || json.Unmarshal(submitted, &proposed) != nil ||
		json.Unmarshal(normalized, &result) != nil || result == nil {
		return normalized, nil
	}
	for _, key := range keys {
		if _, supplied := proposed[key]; supplied {
			return nil, fmt.Errorf("setting %s is system-owned: %w", key, domain.ErrInvalid)
		}
	}
	stored, err := tx.StoredSetting(ctx, owner, attribute)
	if err != nil {
		return nil, err
	}
	var current map[string]json.RawMessage
	if len(stored) > 0 {
		if err := json.Unmarshal(WithoutNullOrganizationSecurity(namespace, name, stored), &current); err != nil {
			return nil, err
		}
	}
	for _, key := range keys {
		delete(result, key)
		if value, present := current[key]; present {
			result[key] = value
		}
	}
	return json.Marshal(result)
}

// WithoutNullOrganizationSecurity treats a legacy stored null security object as absent.
func WithoutNullOrganizationSecurity(namespace, name string, raw json.RawMessage) json.RawMessage {
	if namespace != "core" || name != "org_settings" || !bytes.Contains(raw, []byte("null")) {
		return raw
	}
	var overrides map[string]json.RawMessage
	if json.Unmarshal(raw, &overrides) != nil || string(overrides["security"]) != "null" {
		return raw
	}
	delete(overrides, "security")
	value, _ := json.Marshal(overrides) // The retained values were decoded from valid JSON.
	return value
}

// splitFactSettings writes each top-level key of an object setting that names a fact-backed setting of the entity's
// type to that setting, under its own schema and privilege and in the same transaction, and returns the rest. The face
// folds those settings in at settings.<name>, so a client writes the object back whole (one
// write splits settings back into fact rows and the setting). A key equal to its current value writes and asks
// nothing: an admin writing another user's settings back unchanged is not refused the user's own-only email_contact.
func splitFactSettings(ctx context.Context, tx SettingsTx, id uuid.UUID, namespace string, raw json.RawMessage) (json.RawMessage, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || len(object) == 0 {
		return raw, nil
	}
	facts, err := tx.FactSettings(ctx, id, namespace)
	if err != nil {
		return nil, err
	}
	split := false
	for _, name := range slices.Sorted(maps.Keys(object)) {
		current, ok := facts[name]
		if !ok {
			continue
		}
		value := object[name]
		delete(object, name)
		split = true
		// The current value is encoded compact; an unequal encoding of the same scalar only costs its own privilege check.
		var next bytes.Buffer
		if json.Compact(&next, value) == nil && bytes.Equal(next.Bytes(), current) {
			continue
		}
		if err := writeDeclaredSetting(ctx, tx, id, namespace, name, value); err != nil {
			return nil, err
		}
	}
	if !split {
		return raw, nil
	}
	return json.Marshal(object)
}
