package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func (s *Store) StorageTarget(ctx context.Context, target config.BootstrapStorageTarget) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.EnsureSeedStorageTarget(ctx, sqlc.EnsureSeedStorageTargetParams{
			Name: target.Name, Kind: target.Kind, Endpoint: target.Endpoint, Bucket: target.Bucket,
		})
	})
}

func (s *Store) AssistantExists(ctx context.Context) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedAssistantExists(ctx)
	})
}

func (s *Store) CreateAssistant(ctx context.Context, assistant bootstrap.Assistant) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		in := assistant.Entity
		if err := bound.q.InsertSeedAssistant(ctx, sqlc.InsertSeedAssistantParams{
			ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle,
			DisplayName: &in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description,
		}); err != nil {
			return err
		}
		n, err := bound.q.InsertSeedAssistantCapabilities(ctx, sqlc.InsertSeedAssistantCapabilitiesParams{
			ID: assistant.Entity.ID, Capabilities: assistant.Capabilities,
		})
		if err == nil && int(n) != len(assistant.Capabilities) {
			return fmt.Errorf("assistant capability declaration: %w", domain.ErrNotFound)
		}
		if err != nil {
			return err
		}
		return bound.referenceCreatedFiles(ctx, in.ID, texts(in.Profile.Description)...)
	})
}

func (s *Store) TemplateBound(ctx context.Context, owner uuid.UUID, slot string) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedTemplateBound(ctx, sqlc.SeedTemplateBoundParams{Owner: owner, Slot: slot})
	})
}

func (s *Store) EntityByHandle(ctx context.Context, kind app.AuthorizationEntityType, parent *uuid.UUID, handle string) (uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		id, err := bound.q.SeedEntityByHandle(ctx, sqlc.SeedEntityByHandleParams{EntityType: sqlc.AuthzEntityType(kind), Parent: parent, Handle: handle})
		return id, mapErr(err)
	})
}

func (s *Store) RepairSDGChoices(ctx context.Context, template uuid.UUID, choices []app.ChoiceInput) error {
	data, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.RepairSeedSDGChoices(ctx, sqlc.RepairSeedSDGChoicesParams{Template: template, Choices: data})
	})
}

func (s *Store) OwnerAccount(ctx context.Context, owner uuid.UUID) (uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		return bound.q.SeedOwnerAccount(ctx, owner)
	})
}

func (s *Store) MarkerExists(ctx context.Context, name string) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedMarkerExists(ctx, name)
	})
}

func (s *Store) UserByEmail(ctx context.Context, email string) (uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		id, err := bound.q.SeedUserByEmail(ctx, email)
		return id, mapErr(err)
	})
}

func (s *Store) HasRole(ctx context.Context, actor, resource uuid.UUID, role credential.Role) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedHasRole(ctx, sqlc.SeedHasRoleParams{Actor: actor, Resource: resource, Role: string(role)})
	})
}

func (s *Store) PlanExists(ctx context.Context, name string) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedPlanExists(ctx, name)
	})
}

func (s *Store) CreatePlan(ctx context.Context, plan bootstrap.LicensePlan) error {
	eligible := make([]sqlc.AuthzEntityType, len(plan.AutoAssignTo))
	for i, owner := range plan.AutoAssignTo {
		eligible[i] = sqlc.AuthzEntityType(owner)
	}
	entitlements, err := json.Marshal(append([]bootstrap.Entitlement{}, plan.Entitlements...))
	if err != nil {
		return err
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		id, err := bound.q.InsertSeedPlan(ctx, sqlc.InsertSeedPlanParams{
			Name: plan.Name, Scope: sqlc.AuthzEntityType(plan.Scope), Tier: plan.Tier, SortOrder: plan.SortOrder,
			Enabled: plan.Enabled, RequiresContact: plan.RequiresContact, AutoAssignTo: eligible, Pricing: plan.Pricing,
		})
		if err != nil {
			return err
		}
		return bound.q.InsertSeedEntitlements(ctx, sqlc.InsertSeedEntitlementsParams{Plan: id, Entitlements: entitlements})
	})
}

func (s *Store) EnsureApplicationForm(ctx context.Context, owner, author uuid.UUID, value json.RawMessage) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		present, err := bound.q.SeedApplicationFormExists(ctx, owner)
		if err != nil || present {
			return err
		}
		tx := graphCreationTx{&transaction{BoundStore: bound}}
		return tx.Attribute(ctx, owner, author, "application_form", value)
	})
}

func (s *Store) EnsureArchivedFacts(ctx context.Context, categories map[uuid.UUID]bool) error {
	ids, archived := make([]uuid.UUID, 0, len(categories)), []uuid.UUID{}
	for id, value := range categories {
		ids = append(ids, id)
		if value {
			archived = append(archived, id)
		}
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.SeedArchivedFacts(ctx, sqlc.SeedArchivedFactsParams{Ids: ids, Archived: archived})
	})
}

func (s *Store) LiveSpaceExists(ctx context.Context) (bool, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.SeedLiveSpaceExists(ctx)
	})
}
