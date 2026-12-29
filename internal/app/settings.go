package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type SettingType struct {
	ID             uuid.UUID
	WritePrivilege string
	Etype          []AuthorizationEntityType
	HasSchema      bool
}

type SettingsTx interface {
	BoundAuthorization
	Schemas() *kind.Schemas
	GetSettingType(context.Context, string, string) (SettingType, bool, error)
	SettingTargetType(context.Context, uuid.UUID) (AuthorizationEntityType, error)
	StoredSetting(context.Context, uuid.UUID, uuid.UUID) (json.RawMessage, error)
	SetEntitySetting(context.Context, uuid.UUID, uuid.UUID, json.RawMessage, *uuid.UUID) (json.RawMessage, error) // returns the replaced value
	PatchPlatformSettings(context.Context, uuid.UUID, uuid.UUID, json.RawMessage) error
	SetWellKnownVirtualContributor(context.Context, string, uuid.UUID, []string) ([]WellKnownVirtualContributor, error)
	UpdateActor(context.Context, UpdateActorInput) error // the rest of an update that sets the service-profile marker
	Enqueue(context.Context, []kind.OutboxEvent) error
	Audit() audit.Repository
	Credentials() credential.Repository
	FactSettings(context.Context, uuid.UUID, string) (map[string]json.RawMessage, error)
	PatchNotificationPreferences(context.Context, uuid.UUID, []string, func([]NotificationPurpose) (map[uuid.UUID]NotificationPreferencePatch, error)) error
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
	if namespace == "core" && name == "service_profile" {
		return id, s.serviceProfile(ctx, id, value, nil)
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

// serviceProfile writes a user's service-profile marker, and the rest of an update that comes with it, in one
// transaction; a refused change is recorded too, after that transaction (legacy user.service.ts:1132-1167).
func (s *SettingsService) serviceProfile(ctx context.Context, id uuid.UUID, value json.RawMessage, update *UpdateActorInput) error {
	refused := false // the marker's own check refused, not the rest of the update
	err := s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		err := setServiceProfile(ctx, tx, id, value)
		refused = errors.Is(err, domain.ErrForbidden)
		if err != nil || update == nil {
			return err
		}
		return tx.UpdateActor(ctx, *update)
	})
	if refused {
		return s.refusedServiceProfile(ctx, id, value, "SET_SERVICE_PROFILE", err)
	}
	return err
}

// refusedServiceProfile audits a forbidden marker change under the rule that refused it, and returns the refusal. An
// update without a marker, or one that failed otherwise, is returned as it is. The caller is refused whether or not the
// record of the refusal is written: a failed audit write is reported in the log and does not replace the answer.
func (s *SettingsService) refusedServiceProfile(ctx context.Context, id uuid.UUID, value json.RawMessage, rule string, refusal error) error {
	if value == nil || !errors.Is(refusal, domain.ErrForbidden) {
		return refusal
	}
	if failed := s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		return tx.Audit().Append(ctx, serviceProfileEntry(id, audit.OutcomeRefused, map[string]any{"rejected_rule": rule, "service_profile": value}))
	}); failed != nil {
		RequestLogger(ctx).Error("audit of a refused service profile change failed", zap.Stringer("user", id), zap.String("rejected_rule", rule), zap.Error(failed))
	}
	return refusal
}

// setServiceProfile writes a user's service-profile marker, the precondition of a Platform Spaces Reader grant that keeps
// the user out of search, and records the change with the previous value in its transaction (legacy
// user.service.ts:1168-1214). Its write privilege is asked on the platform, non-cascading (legacy user.service.ts:1126-1131).
func setServiceProfile(ctx context.Context, tx SettingsTx, id uuid.UUID, value json.RawMessage) error {
	st, ok, err := tx.GetSettingType(ctx, "core", "service_profile")
	if err != nil || !ok {
		return cmp.Or(err, domain.ErrInvalid)
	}
	read := AuthorizationPrivilege(credential.PrivilegeRead().String())
	if err := requireDecisions(ctx, tx, []AuthorizationDemand{{id, read}, {entity.PlatformID, AuthorizationPrivilege(st.WritePrivilege)}}); err != nil {
		return err
	}
	if etype, err := tx.SettingTargetType(ctx, id); err != nil || !slices.Contains(st.Etype, etype) {
		return cmp.Or(err, domain.ErrInvalid)
	}
	// the write returns the value it replaced, so a concurrent change cannot make the audited previous value stale
	previous, err := storeDeclaredSetting(ctx, tx, id, st, "core", "service_profile", value)
	if err != nil {
		return err
	}
	entry := serviceProfileEntry(id, audit.OutcomeCommitted, map[string]any{"previous": previous, "service_profile": value})
	// a Roles Admin changing another user's marker is audited with the role that authorised it
	if entry.InitiatorRole, err = tx.Audit().AuthorisingRole(ctx, &id, "roles-admin"); err != nil {
		return err
	}
	if err = tx.Audit().Append(ctx, entry); err != nil {
		return err
	}
	return EntityChanged(ctx, tx, id)
}

func serviceProfileEntry(user uuid.UUID, outcome audit.Outcome, details map[string]any) *audit.Write {
	payload, _ := json.Marshal(details) // a marker value and its previous one were decoded from valid JSON
	return &audit.Write{Category: "platform_role_assignment", Action: "set_service_profile", SubjectID: &user, Outcome: outcome, Payload: payload}
}

func admitDeclaredSetting(ctx context.Context, tx SettingsTx, id uuid.UUID, namespace, name string, requireVisibility bool) (SettingType, error) {
	st, ok, err := tx.GetSettingType(ctx, namespace, name)
	if err != nil {
		return st, err
	}
	author := VerdictActor(ctx)
	internalOnly := st.WritePrivilege == "internal"
	// Mask invisible targets even for unknown or internal-only settings.
	switch {
	case !ok, st.WritePrivilege == "", internalOnly:
		if id != author || internalOnly {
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
		if err == nil && !allowed {
			err = domain.ErrForbidden
		}
		return st, err
	default:
		if err := requireDemands(ctx, tx, id, st.WritePrivilege); err != nil {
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
	_, err = storeDeclaredSetting(ctx, tx, id, st, namespace, name, value)
	return err
}

func storeDeclaredSetting(ctx context.Context, tx SettingsTx, id uuid.UUID, st SettingType, namespace, name string, value json.RawMessage) (json.RawMessage, error) {
	author := VerdictActor(ctx)
	var err error
	raw := value
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	submitted := raw
	if raw, err = splitFactSettings(ctx, tx, id, namespace, raw); err != nil {
		return nil, err
	}
	if st.HasSchema {
		raw, err = normalizeSetting(ctx, tx, id, st.ID, namespace, name, submitted, raw)
		if err != nil {
			return nil, err
		}
	}
	if namespace == "core" && (name == "user_settings" || name == "org_settings") {
		raw, err = tx.Schemas().Overrides(namespace, name, raw)
		if err != nil {
			return nil, err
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
