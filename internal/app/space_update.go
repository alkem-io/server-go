package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type UpdateSpaceInput struct {
	ID               uuid.UUID
	Profile          *ProfilePatch
	Facets           []AttributeInput
	Handle           *string
	Tags             []string
	Guidelines       json.RawMessage
	Settings         json.RawMessage
	ApplicationForm  json.RawMessage
	Listed           *bool
	SearchVisibility *string
}

// SpaceFacts are the space's rule-read settings, stored only as entity_fact rows;
// privacy (setSpaceAudience) and visibility (the status lifecycle) have their own intents and are not settings.
type SpaceFacts struct {
	AllowCallouts               *bool   `json:"allow_callouts,omitempty"`
	AllowGuests                 *bool   `json:"allow_guests,omitempty"`
	AllowPlatformSupportAsAdmin *bool   `json:"allow_platform_support_as_admin,omitempty"`
	AllowSubspaces              *bool   `json:"allow_subspaces,omitempty"`
	InheritMembership           *bool   `json:"inherit_membership,omitempty"`
	MembershipPolicy            *string `json:"membership_policy,omitempty"`
	SubspaceInvites             *bool   `json:"subspace_invites,omitempty"`
}

// MergeInto writes the facts into a settings object as flat fact-id keys, the read half of SplitSpaceSettings.
func (f SpaceFacts) MergeInto(settings map[string]any) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &settings)
}

// SpaceSettings is Space.settings as one typed value: the facts beside the core.space_settings keys, flat.
type SpaceSettings struct {
	Facts SpaceFacts
	Core  map[string]json.RawMessage
}

// SplitSpaceSettings divides a flat settings object into its fact keys and its core.space_settings keys.
func SplitSpaceSettings(raw json.RawMessage) (SpaceSettings, error) {
	var settings SpaceSettings
	if err := json.Unmarshal(raw, &settings.Core); err != nil || settings.Core == nil {
		return settings, fmt.Errorf("settings must be an object: %w", domain.ErrInvalid)
	}
	if err := json.Unmarshal(raw, &settings.Facts); err != nil {
		return settings, fmt.Errorf("settings fact value: %w: %w", domain.ErrInvalid, err)
	}
	var present map[string]json.RawMessage
	facts, err := json.Marshal(settings.Facts)
	if err == nil {
		err = json.Unmarshal(facts, &present)
	}
	if err != nil {
		return settings, err
	}
	for key := range present {
		delete(settings.Core, key)
	}
	return settings, nil
}

// SpaceUpdate is the validated write: every value normalized, the merged core settings whole.
type SpaceUpdate struct {
	Profile *ProfilePatch
	Handle  *string
	Tags    []string
	Facts   SpaceFacts
	Core    json.RawMessage
}

// UpdateSpace edits a space under UPDATE (legacy updateSpace/updateSpaceSettings); a handle also needs the type's
// handle_rename_requires (UPDATE_NAMEID), each attribute its declared write privilege. A display-name change renames
// the space's content rooms in the same transaction (in the adapter).
func (s *SpaceWriteService) UpdateSpace(ctx context.Context, in UpdateSpaceInput) error {
	if in.Listed != nil || in.SearchVisibility != nil {
		return fmt.Errorf("listed and searchVisibility are pack and hub fields: %w", domain.ErrInvalid)
	}
	attributes := slices.Clone(in.Facets)
	for _, a := range []AttributeInput{{"core", "guidelines", in.Guidelines}, {"core", "application_form", in.ApplicationForm}} {
		if a.Value != nil {
			attributes = append(attributes, a)
		}
	}
	var settings *SpaceSettings
	if in.Settings != nil {
		split, err := SplitSpaceSettings(in.Settings)
		if err != nil {
			return err
		}
		settings = &split
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		repo := tx.SpaceWrites()
		if err := writer(ctx); err != nil {
			return err
		}
		update := SpaceUpdate{Profile: in.Profile, Handle: in.Handle, Tags: in.Tags}
		admitted, declared, err := admitAttributes(ctx, tx.Attributes(), in.ID, attributes)
		if err != nil {
			return err
		}
		privileges := append([]string{privilegeUpdate}, declared...)
		if in.Handle != nil {
			required, err := repo.HandleRenameRequires(ctx, in.ID)
			if err != nil {
				return err
			}
			privileges = append(privileges, required...)
		}
		if err := requireDemands(ctx, repo, in.ID, privileges...); err != nil {
			return err
		}
		if settings != nil {
			if err := update.settings(tx.Attributes().Schemas(), settings); err != nil {
				return err
			}
		}
		return writeSpaceContentUpdate(ctx, tx, in.ID, update, admitted)
	})
}

func writeSpaceContentUpdate(ctx context.Context, tx Transaction, id uuid.UUID, update SpaceUpdate, admitted []AttributeInput) error {
	events, err := tx.SpaceWrites().Update(ctx, id, update)
	if err != nil {
		return err
	}
	if err := tx.Attributes().WriteAttributes(ctx, id, ActorFrom(ctx).Effective, admitted); err != nil {
		return err
	}
	events = append(events, ContributionFact(ctx, kind.SpaceContentEdited, id, ""))
	if update.Profile != nil || update.Tags != nil || slices.ContainsFunc(admitted, func(attribute AttributeInput) bool {
		return attribute.Namespace == "core" && attribute.Name == "purpose"
	}) {
		events = append(events, EntityChangedEvent(id, nil, nil))
	}
	return tx.Enqueue(ctx, events)
}

// settings refuses system-owned keys, then normalizes the supplied core keys, which the write merges over the stored
// value per key (legacy merges per field), and carries the facts.
func (u *SpaceUpdate) settings(schemas *kind.Schemas, settings *SpaceSettings) error {
	if readOnly := slices.DeleteFunc(schemas.ReadOnly("core", "space_settings"), func(k string) bool { return settings.Core[k] == nil }); len(readOnly) > 0 {
		return fmt.Errorf("settings %v are system-owned: %w", readOnly, domain.ErrInvalid)
	}
	raw, err := json.Marshal(settings.Core)
	if err != nil {
		return err
	}
	if u.Core, err = schemas.NormalizePatch("core", "space_settings", raw); err != nil {
		return fmt.Errorf("settings: %w: %w", domain.ErrInvalid, err)
	}
	u.Facts = settings.Facts
	return nil
}
