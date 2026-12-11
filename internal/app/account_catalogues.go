package app

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type CatalogueCreation struct {
	Privilege      string
	Available      bool
	Listed         bool
	DiscoveryScope string
}

type NewCatalogue struct {
	Account   uuid.UUID
	Type      AuthorizationEntityType
	Blueprint json.RawMessage
	Subdomain *string
	Selection *CatalogueSelection
}

type CatalogueSelection struct {
	Mode         string   `json:"type"`
	StatusFilter []string `json:"status_filter,omitempty"`
}

type CatalogueUpdate struct {
	ID             uuid.UUID
	Profile        *ProfilePatch
	Listed         *bool
	DiscoveryScope *string
	StatusFilter   []string
}

// The hostname label follows legacy SUBDOMAIN_PATTERN at 29f3090c8.
var catalogueSubdomain = regexp.MustCompile(`^[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

const catalogueSelectionName = "innovation_hub_settings"

func (s Creation) CreateCatalogue(ctx context.Context, in NewCatalogue) (uuid.UUID, error) {
	if err := in.validateSelection(); err != nil {
		return uuid.Nil, err
	}
	var blueprint profileBlueprint[struct{}]
	if err := blueprint.decode(in.Blueprint, in.Type); err != nil || len(blueprint.References) != 0 {
		return uuid.Nil, domain.ErrInvalid
	}
	id, actor := uuid.Must(uuid.NewV7()), VerdictActor(ctx)
	node := NewEntity{ID: id, Parent: in.Account, Author: actor, Type: in.Type, Profile: blueprint.profile()}
	if err := validCreation(node.Parent, actor, node.Profile); err != nil {
		return uuid.Nil, err
	}
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		policy, err := admitCatalogueCreation(ctx, tx, node)
		if err != nil {
			return err
		}
		assets, err := blueprint.bindAssets(ctx, tx, &node.Profile)
		if err != nil {
			return err
		}
		if err := in.write(ctx, tx, node, policy); err != nil {
			return err
		}
		return blueprint.persistProfile(ctx, tx, id, assets)
	})
	return id, err
}

func admitCatalogueCreation(ctx context.Context, tx CreationTx, node NewEntity) (CatalogueCreation, error) {
	policy, err := tx.CatalogueCreation(ctx, node.Parent, node.Type)
	if err != nil {
		return policy, err
	}
	grants := tx.Credentials()
	privilege, _ := credential.ParsePrivilege(policy.Privilege)
	allowed, err := grants.HasPrivilege(ctx, node.Author, node.Parent, privilege)
	if err != nil {
		return policy, err
	}
	if !allowed {
		return policy, domain.ErrForbidden
	}
	if policy.Available {
		return policy, nil
	}
	// The licence manager has a capacity exception after CREATE is established.
	override, err := grants.HasPrivilege(ctx, node.Author, node.Parent, credential.PrivilegeAccountLicenseManage())
	if err == nil && !override {
		err = domain.ErrEntitlement
	}
	return policy, err
}

func (in NewCatalogue) validateSelection() error {
	switch in.Type {
	case "innovation_pack":
		if in.Subdomain == nil && in.Selection == nil {
			return nil
		}
	case "innovation_hub":
		if in.Subdomain != nil && catalogueSubdomain.MatchString(*in.Subdomain) && in.Selection != nil {
			if in.Selection.valid() {
				return nil
			}
		}
	}
	return domain.ErrInvalid
}

func (s CatalogueSelection) valid() bool {
	return s.Mode == "list" && s.StatusFilter == nil || s.Mode == "visibility" && len(s.StatusFilter) > 0
}

func (in NewCatalogue) write(ctx context.Context, tx CreationTx, node NewEntity, policy CatalogueCreation) error {
	if in.Type == "innovation_pack" {
		return tx.Pack(ctx, node, NewPack{Profile: node.Profile, Listed: policy.Listed, DiscoveryScope: policy.DiscoveryScope})
	}
	raw, _ := json.Marshal(in.Selection)
	setting, err := tx.PostCreation().Schemas().Normalize("core", catalogueSelectionName, raw)
	if err != nil {
		return invalidCarrier("hub selection", err)
	}
	if err := tx.Hub(ctx, node, *in.Subdomain, policy); err != nil {
		return err
	}
	return tx.Attribute(ctx, node.ID, node.Author, catalogueSelectionName, setting)
}

func (s Creation) UpdateCatalogue(ctx context.Context, in CatalogueUpdate) error {
	if in.Profile != nil && in.Profile.DisplayName != nil && !validCreationTitle(*in.Profile.DisplayName) {
		return domain.ErrInvalid
	}
	actor := VerdictActor(ctx)
	return s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		kind, err := tx.CatalogueType(ctx, in.ID)
		if err != nil {
			return err
		}
		allowed, err := tx.Credentials().HasPrivilege(ctx, actor, in.ID, credential.PrivilegeUpdate())
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if in.StatusFilter != nil {
			if kind != "innovation_hub" {
				return domain.ErrInvalid
			}
			if err := writeCatalogueStatusFilter(ctx, tx, in, actor); err != nil {
				return err
			}
		}
		return tx.EditCatalogue(ctx, in)
	})
}

func writeCatalogueStatusFilter(ctx context.Context, tx CreationTx, in CatalogueUpdate, actor uuid.UUID) error {
	raw, err := tx.CatalogueSelection(ctx, in.ID, catalogueSelectionName)
	if err != nil {
		return err
	}
	var existing CatalogueSelection
	if err := json.Unmarshal(raw, &existing); err != nil || existing.Mode != "list" && existing.Mode != "visibility" {
		return domain.ErrUnavailable
	}
	existing.StatusFilter = in.StatusFilter
	if !existing.valid() {
		return domain.ErrInvalid
	}
	encoded, _ := json.Marshal(existing)
	attrs := tx.Attributes()
	value, err := attrs.Schemas().Normalize("core", catalogueSelectionName, encoded)
	if err != nil {
		return invalidCarrier("hub selection", err)
	}
	return attrs.WriteAttributes(ctx, in.ID, actor, []AttributeInput{{Namespace: "core", Name: catalogueSelectionName, Value: value}})
}

func (s Creation) RetireCatalogue(ctx context.Context, id uuid.UUID, template bool) (uuid.UUID, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, err
	}
	var parent uuid.UUID
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		root, err := tx.Entities().FindByID(ctx, id)
		if err != nil {
			return err
		}
		if template != (root.Type == "template") || !slices.Contains([]entity.Type{"template", "innovation_pack", entity.TypeInnovationHub}, root.Type) {
			return domain.ErrNotFound
		}
		decision, err := DeleteBlockers(ctx, tx, id, 0)
		if err != nil {
			return err
		}
		if !decision.Allowed {
			return domain.ErrConflict
		}
		parent = root.ParentID
		tree, err := tx.Posts().RetirementTree(ctx, id)
		if err != nil {
			return err
		}
		if err := retireTemplateDefaults(ctx, tx, tree); err != nil {
			return err
		}
		if err := retireContentInTx(ctx, tx, tree, RemoveDocument); err != nil {
			return err
		}
		if root.Type != entity.TypeInnovationHub {
			if err := EntityChanged(ctx, tx, id); err != nil || template {
				return err
			}
		}
		return auditCatalogueRetirement(ctx, tx, root)
	})
	return parent, err
}

// Legacy records a platform resource audit for the operator's CFA path.
func auditCatalogueRetirement(ctx context.Context, tx Transaction, root *entity.Entity) error {
	platform, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegePlatformContentFullAccess())
	if err != nil || !platform {
		return err
	}
	action := "deleteInnovationPack"
	if root.Type == entity.TypeInnovationHub {
		action = "deleteInnovationHub"
	}
	return tx.Audit().Append(ctx, &audit.Write{Category: "platform_resource", Action: action, SubjectID: &root.ID,
		InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted})
}
