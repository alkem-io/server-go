package app

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *SettingsService) SetSecondFactorRequirement(ctx context.Context, id uuid.UUID, required bool) (uuid.UUID, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, err
	}
	err := s.Tx.WithSettings(ctx, func(ctx context.Context, tx SettingsTx) error {
		scope, name, field := "organization", "org_settings", "second_factor_required"
		subject, role := &id, audit.InitiatorSelf
		if id == entity.PlatformID {
			scope, name, field = "platform", "platform_settings", "second_factor_required_for_platform_roles"
			subject, role = nil, audit.InitiatorPlatformAdmin
		}
		st, err := admitDeclaredSetting(ctx, tx, id, "core", name, subject != nil)
		if err != nil {
			return err
		}
		stored, err := tx.StoredSetting(ctx, id, st.ID)
		if err != nil {
			return err
		}
		var defaults struct {
			Security struct {
				Required bool `json:"second_factor_required"`
			} `json:"security"`
		}
		if subject != nil {
			raw, err := tx.Schemas().Normalize("core", name, []byte("{}"))
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &defaults); err != nil {
				return err
			}
		}
		updated, wasRequired, since, err := secondFactorRuleChange(stored, field, required, defaults.Security.Required)
		if err != nil || updated == nil {
			return err
		}
		if subject != nil {
			updated, err = tx.Schemas().Overrides("core", name, updated)
			if err != nil {
				return err
			}
		}
		author := VerdictActor(ctx)
		if _, err := tx.SetEntitySetting(ctx, id, st.ID, updated, &author); err != nil {
			return err
		}
		payload, _ := json.Marshal(struct {
			Scope        string          `json:"scope"`
			From         bool            `json:"from"`
			To           bool            `json:"to"`
			Since        json.RawMessage `json:"since"`
			Organization *uuid.UUID      `json:"organizationId,omitempty"`
		}{Scope: scope, From: wasRequired, To: required, Since: since, Organization: subject})
		return tx.Audit().Append(ctx, &audit.Write{
			Category: audit.CategoryAuthentication, Action: string(audit.OutcomeConfigurationChanged),
			Outcome: audit.OutcomeConfigurationChanged, SubjectID: subject, InitiatorRole: role, Payload: payload,
		})
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func secondFactorRuleChange(stored json.RawMessage, field string, required, old bool) (json.RawMessage, bool, json.RawMessage, error) {
	value := map[string]json.RawMessage{}
	if len(stored) != 0 {
		if err := json.Unmarshal(stored, &value); err != nil {
			return nil, false, nil, err
		}
	}
	var security map[string]json.RawMessage
	if raw := value["security"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &security); err != nil {
			return nil, false, nil, err
		}
	}
	if raw := security[field]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &old); err != nil {
			return nil, false, nil, err
		}
	}
	if old == required {
		return nil, old, nil, nil
	}
	if value == nil {
		value = make(map[string]json.RawMessage)
	}
	if security == nil {
		security = make(map[string]json.RawMessage)
	}
	startKey := field + "_since"
	since := security[startKey]
	if required {
		since = strconv.AppendQuote(nil, time.Now().UTC().Format(time.RFC3339Nano))
		security[field], security[startKey] = json.RawMessage("true"), since
	} else {
		security[field] = json.RawMessage("false")
		delete(security, startKey)
	}
	securityValue, _ := json.Marshal(security) // Stored leaves have already been decoded as valid JSON.
	value["security"] = securityValue
	updated, _ := json.Marshal(value)
	return updated, old, since, nil
}
