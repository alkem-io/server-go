package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

const adminEmail = "admin@alkem.io"

var (
	assistantID = uuid.MustParse("068b7478-0abd-4f19-906b-e1534f3b71b7")
	aiServerID  = uuid.MustParse("00000000-0000-0000-0000-000000000003")
	// each seeded forum category's archived fact: newsletter and the four categories the forum reorganisation retired
	// are archived (alkem-io/client-web#10932)
	forumCategoriesArchived = map[uuid.UUID]bool{
		uuid.MustParse("00000000-0000-0000-0000-000000000030"): false, // releases
		uuid.MustParse("00000000-0000-0000-0000-000000000031"): true,  // newsletter
		uuid.MustParse("00000000-0000-0000-0000-000000000032"): false, // tips-and-tricks
		uuid.MustParse("00000000-0000-0000-0000-000000000033"): false, // help
		uuid.MustParse("00000000-0000-0000-0000-000000000034"): true,  // platform-functionalities
		uuid.MustParse("00000000-0000-0000-0000-000000000035"): true,  // community-building
		uuid.MustParse("00000000-0000-0000-0000-000000000036"): true,  // challenge-centric
		uuid.MustParse("00000000-0000-0000-0000-000000000037"): true,  // other
	}
)

type LicensePlan struct {
	Name, Scope, Tier        string
	SortOrder                int32
	Enabled, RequiresContact bool
	AutoAssignTo             []string
	Pricing                  json.RawMessage
	Entitlements             []Entitlement
}

type Entitlement struct {
	Name     string `json:"name"`
	Quantity *int32 `json:"quantity"`
}

type Assistant struct {
	Entity       app.NewEntity
	Capabilities []string
}

type Repository interface {
	app.CreationRepository
	StorageTarget(context.Context, config.BootstrapStorageTarget) error
	AssistantExists(context.Context) (bool, error)
	CreateAssistant(context.Context, Assistant) error
	TemplateBound(context.Context, uuid.UUID, string) (bool, error)
	EntityByHandle(context.Context, app.AuthorizationEntityType, *uuid.UUID, string) (uuid.UUID, error)
	RepairSDGChoices(context.Context, uuid.UUID, []app.ChoiceInput) error
	OwnerAccount(context.Context, uuid.UUID) (uuid.UUID, error)
	MarkerExists(context.Context, string) (bool, error)
	UserByEmail(context.Context, string) (uuid.UUID, error)
	HasRole(context.Context, uuid.UUID, uuid.UUID, credential.Role) (bool, error)
	PlanExists(context.Context, string) (bool, error)
	CreatePlan(context.Context, LicensePlan) error
	EnsureApplicationForm(context.Context, uuid.UUID, uuid.UUID, json.RawMessage) error
	LiveSpaceExists(context.Context) (bool, error)
	EnsureArchivedFacts(context.Context, map[uuid.UUID]bool) error
}

func Run(ctx context.Context, repo Repository, cfg config.Bootstrap, author uuid.UUID, logger *zap.Logger) error {
	b := seed{repo: repo, create: app.Creation{Repo: repo}, cfg: cfg, author: author}
	return b.run(app.WithActor(ctx, app.ActorContext{Requester: author, Effective: author}), logger)
}

type seed struct {
	repo          Repository
	create        app.Creation
	cfg           config.Bootstrap
	author        uuid.UUID
	host, account uuid.UUID
}

func (b *seed) run(ctx context.Context, logger *zap.Logger) error {
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"storage targets", b.storage}, {"platform assistant", b.assistant},
		{"platform templates", b.templates}, {"host organization", b.organization},
		{"classification pack", b.classifications}, {"Guidance virtual contributor", b.guidance},
		{"bootstrap users", b.users}, {"host organization admin", b.hostAdmin},
		{"license plans", b.plans}, {"platform application form", b.applicationForm},
		{"default space", b.defaultSpace}, {"forum category archived facts", b.archivedFacts},
	}
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step.run(ctx); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
		logger.Debug("bootstrap step complete", zap.String("step", step.name))
	}
	return nil
}

func (b *seed) storage(ctx context.Context) error {
	for _, target := range b.cfg.StorageTargets {
		if err := b.repo.StorageTarget(ctx, target); err != nil {
			return fmt.Errorf("%s: %w", target.Name, err)
		}
	}
	return nil
}

func (b *seed) assistant(ctx context.Context) error {
	present, err := b.repo.AssistantExists(ctx)
	if err != nil || present {
		return err
	}
	handle, tagline := "virtual-assistant", "Alkemio web AI assistant"
	return b.repo.CreateAssistant(ctx, Assistant{
		Entity: app.NewEntity{ID: assistantID, Parent: entity.PlatformID, Author: b.author,
			Type: "service_actor", Handle: &handle, Profile: app.CreationProfile{Name: "AI Assistant", Tagline: &tagline}},
		Capabilities: []string{"search_content", "list_whiteboards", "analyze_whiteboard", "analyze_contributions",
			"analyze_audit_log", "community_activity_summary", "navigate_templates"},
	})
}

func (b *seed) templates(ctx context.Context) error {
	templates, err := PlatformTemplates()
	if err != nil {
		return err
	}
	for _, spec := range templates {
		present, err := b.repo.TemplateBound(ctx, entity.PlatformID, spec.Slot)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		if _, err := b.create.CreateTemplate(ctx, entity.PlatformID, b.author, spec); err != nil {
			return fmt.Errorf("%s: %w", spec.Slot, err)
		}
	}
	return nil
}

func (b *seed) organization(ctx context.Context) error {
	const handle = "eco1host"
	host, err := b.repo.EntityByHandle(ctx, "organization", &entity.PlatformID, handle)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		key := handle
		b.host, b.account, err = b.create.CreateOrganization(ctx, entity.PlatformID, b.author, &key, app.CreationProfile{Name: "Eco1 Host"})
	case err == nil:
		b.host = host
		b.account, err = b.repo.OwnerAccount(ctx, host)
	}
	return err
}

func (b *seed) classifications(ctx context.Context) error {
	handle := "platform-classifications"
	pack, err := b.repo.EntityByHandle(ctx, "innovation_pack", nil, handle)
	if errors.Is(err, domain.ErrNotFound) {
		description := "Platform default Classification Templates."
		pack, err = b.create.CreateInnovationPack(ctx, b.account, b.author, app.NewPack{
			Handle: &handle, Profile: app.CreationProfile{Name: "Classifications", Description: &description},
			Listed: true, DiscoveryScope: "public",
		})
	}
	if err != nil {
		return err
	}
	key, description := "sdgs", "The UN Sustainable Development Goals."
	template, err := b.repo.EntityByHandle(ctx, "template", &pack, key)
	if err == nil {
		return b.repo.RepairSDGChoices(ctx, template, sdgs)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	_, err = b.create.CreateTemplate(ctx, pack, b.author, app.NewTemplate{
		Handle: &key, Profile: app.CreationProfile{Name: "SDGs", Description: &description}, Kind: "classification", Choices: sdgs,
	})
	return err
}

func (b *seed) guidance(ctx context.Context) error {
	const marker = "CHAT_GUIDANCE"
	present, err := b.repo.MarkerExists(ctx, marker)
	if err != nil || present {
		return err
	}
	handle, description := "guidance", "Guidance Virtual Contributor"
	_, err = b.create.CreateVirtualContributor(ctx, b.account, aiServerID, b.author, app.NewContributor{
		Handle: &handle, Profile: app.CreationProfile{Name: "Guidance", Description: &description}, Engine: "guidance",
		KnowledgeKind: "external", PersonaConfig: json.RawMessage(`{"prompts":[]}`),
		Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":["discussion-tagging"]}`),
		Marker:   marker, KnowledgeName: "Knowledge Base for Virtual Contributor",
	})
	return err
}

func (b *seed) users(ctx context.Context) error {
	users := append([]app.NewUser{}, platformUsers...)
	for _, extra := range b.cfg.ExtraUsers {
		user := app.NewUser{Email: extra.Email, FirstName: extra.FirstName, LastName: extra.LastName,
			Profile: app.CreationProfile{Name: extra.DisplayName}}
		for _, role := range extra.PlatformRoles {
			user.PlatformRoles = append(user.PlatformRoles, credential.Role(role))
		}
		users = append(users, user)
	}
	for _, user := range users {
		_, err := b.repo.UserByEmail(ctx, strings.ToLower(user.Email))
		if errors.Is(err, domain.ErrNotFound) {
			_, err = b.create.CreateUser(ctx, entity.PlatformID, b.author, user)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", user.Email, err)
		}
	}
	return nil
}

func (b *seed) hostAdmin(ctx context.Context) error {
	admin, err := b.repo.UserByEmail(ctx, adminEmail)
	if err != nil {
		return err
	}
	for _, role := range []credential.Role{"associate", "admin"} {
		present, err := b.repo.HasRole(ctx, admin, b.host, role)
		if err != nil {
			return err
		}
		if !present {
			if err := b.create.AssignRole(ctx, b.author, admin, b.host, role); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *seed) plans(ctx context.Context) error {
	for _, plan := range licensePlans {
		present, err := b.repo.PlanExists(ctx, plan.Name)
		if err != nil {
			return err
		}
		if !present {
			if err := b.repo.CreatePlan(ctx, plan); err != nil {
				return fmt.Errorf("%s: %w", plan.Name, err)
			}
		}
	}
	return nil
}

func (b *seed) applicationForm(ctx context.Context) error {
	return b.repo.EnsureApplicationForm(ctx, entity.PlatformID, b.author, json.RawMessage(`{"description":"","questions":[]}`))
}

func (b *seed) archivedFacts(ctx context.Context) error {
	return b.repo.EnsureArchivedFacts(ctx, forumCategoriesArchived)
}

func (b *seed) defaultSpace(ctx context.Context) error {
	present, err := b.repo.LiveSpaceExists(ctx)
	if err != nil || present {
		return err
	}
	handle, tagline := "eco1", "An empty space to be populated"
	_, err = b.create.CreateSpace(ctx, entity.PlatformID, b.author, app.NewSpace{
		Handle: &handle, Account: &b.account, Profile: app.CreationProfile{Name: "Default Space", Tagline: &tagline},
	})
	return err
}
