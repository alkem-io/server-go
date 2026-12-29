package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type CreationRepository interface {
	WithCreation(context.Context, func(context.Context, CreationTx) error) error
}

type CreationTx interface {
	Transaction
	agentWriteRows
	userGraphWriter
	Attribute(context.Context, uuid.UUID, uuid.UUID, string, json.RawMessage) error
	Organization(context.Context, NewEntity, uuid.UUID, *OrganizationDetails) error
	ActorWrites() ActorGraphWrites
	BlueprintAsset(context.Context, uuid.UUID, string, int64) error
	Pack(context.Context, NewEntity, NewPack) error
	Hub(context.Context, NewEntity, string, CatalogueCreation) error
	CatalogueCreation(context.Context, uuid.UUID, AuthorizationEntityType) (CatalogueCreation, error)
	CatalogueType(context.Context, uuid.UUID) (AuthorizationEntityType, error)
	CatalogueSelection(context.Context, uuid.UUID, string) (json.RawMessage, error)
	EditCatalogue(context.Context, CatalogueUpdate) error
	DeletePreflightRows
	ParkVirtualContributors(context.Context, []uuid.UUID, *uuid.UUID) error
	ScrubVirtualContributors(context.Context, []uuid.UUID, *uuid.UUID) error
	ClearTemplateDefaults(context.Context, []uuid.UUID) ([]ClearedTemplateDefault, error)
	Contributor(context.Context, NewEntity, uuid.UUID, uuid.UUID, NewContributor) error
	Grant(context.Context, *credential.Credential) error
	Template(context.Context, NewEntity, string, json.RawMessage) error
	SetTemplateDefault(context.Context, uuid.UUID, string, uuid.UUID) error
	Choices(context.Context, uuid.UUID, uuid.UUID, string, json.RawMessage, []ChoiceInput) (map[string]uuid.UUID, error)
	SpaceTemplate(ctx context.Context, parent uuid.UUID, slot string, template *uuid.UUID) (SpaceTemplate, error)
	SpaceBodies(ctx context.Context, parent uuid.UUID, root *uuid.UUID, includeDescendants, includePosts bool) ([]SourceSpace, error)
	LastSpacePostOrder(context.Context, uuid.UUID) (int32, error)
	SpaceAdmission(ctx context.Context, gate, parent, template, actor uuid.UUID, account *uuid.UUID) (SpaceAdmission, error)
	SpacePlans(ctx context.Context, account uuid.UUID) ([]SpacePlan, error)
	Space(ctx context.Context, space NewEntity, account, origin *uuid.UUID, body SpaceBody, creatorRoles bool) error
	SpaceCopy(ctx context.Context, id, parent uuid.UUID, description *string) error
	Labels(ctx context.Context, entity uuid.UUID, tags []string) error
	SourceKeys(ctx context.Context, source uuid.UUID) (map[uuid.UUID]string, error)
	SourceReferences(ctx context.Context, owners []uuid.UUID) ([]SourceReference, error)
	InsertReferences(ctx context.Context, references []NewReference) error
	OrganizationAccount(ctx context.Context, organization, actor uuid.UUID) (account *uuid.UUID, held bool, err error)
	SetPostComments(context.Context, uuid.UUID, bool) error
	SetCurrentStage(context.Context, uuid.UUID, uuid.UUID) error
	Room(context.Context, NewEntity, string) error
	BodyPost(context.Context, NewEntity, *uuid.UUID, SpaceBodyPost) error
	AssignSpacePlans(ctx context.Context, space, author uuid.UUID, plan *uuid.UUID) error
	Mark(context.Context, string, uuid.UUID) error
}

type ActorGraphWrites interface {
	ActorRepository
	LinkRepository
}

type userGraphWriter interface {
	User(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, NewUser) error
	AssistantDefaults(context.Context, uuid.UUID) error
}

type NewEntity struct {
	ID, Parent, Author uuid.UUID
	Type               AuthorizationEntityType
	Handle             *string
	Profile            CreationProfile
}

type CreationProfile struct {
	Name        string
	Tagline     *string
	Description *string
}

type NewUser struct {
	Email, FirstName, LastName string
	Profile                    CreationProfile
	Service                    bool
	PlatformRoles              []credential.Role
}

type NewPack struct {
	Handle         *string
	Profile        CreationProfile
	Listed         bool
	DiscoveryScope string
}

type NewContributor struct {
	Handle                *string
	Profile               CreationProfile
	Engine, KnowledgeKind string
	KnowledgeEntity       *uuid.UUID
	PersonaConfig         json.RawMessage
	Settings              json.RawMessage
	Marker                string
	KnowledgeName         string
}

type NewTemplate struct {
	Handle  *string
	Profile CreationProfile
	Kind    string
	Slot    string
	Level   int
	Body    SpaceBody
	Choices []ChoiceInput
}

type NewSpace struct {
	Handle         *string
	Profile        CreationProfile // supplied fields overlay the source's
	Account        *uuid.UUID
	Template, Plan *uuid.UUID
	Tags           []string // nil keeps the source's
	Public         bool     // the createSpace intent (gate, plan, roles), not the bootstrap
	Blueprint      json.RawMessage
	Status         string                                  // a top-level space's starting visibility; empty is active
	staged         map[uuid.UUID]*preparedPostDocumentCopy // the template's Yjs slots, prepared before the transaction
}

// SourceReference is one reference of a copied source entity, as the creation reads it.
type SourceReference struct {
	Owner, Target       uuid.UUID
	Role, TargetType    string
	SortOrder, Position int32
	TargetTypes         []string // the role's declared target types; nil admits any
	// F1's READ on Target, decided from the capture.
	Readable bool `json:"-"`
}

type NewReference struct {
	Owner     uuid.UUID `json:"owner"`
	Target    uuid.UUID `json:"target"`
	Role      string    `json:"role"`
	SortOrder int32     `json:"sort_order"`
}

type SpaceTemplate struct {
	ID    uuid.UUID
	Kind  string
	Ready bool // template_ready, the canonical gate before a copy
}

// SourceSpace is one captured source space and its body.
type SourceSpace struct {
	ID, Parent uuid.UUID
	Body       SpaceBody
}

type SpaceBody struct {
	Profile      CreationProfile
	Tags         []string
	CurrentStage *string
	Settings     json.RawMessage
	Facts        map[string]any
	Flow         json.RawMessage
	Stages       []ChoiceInput
	Posts        []SpaceBodyPost
}

type ChoiceInput struct {
	Key         string          `json:"key,omitempty"`
	Value       string          `json:"value"`
	Description *string         `json:"description"`
	SortOrder   int32           `json:"sort_order"`
	Settings    json.RawMessage `json:"settings"`
}

type SpaceBodyPost struct {
	Source               uuid.UUID
	Tags                 []string
	Handle, Kind, Stage  string
	Profile              CreationProfile
	SortOrder            int32
	Settings             json.RawMessage
	AllowedResponseTypes []string
	BoardFraming         string
	ResponsePolicy       json.RawMessage
	ResponseLimit        *int64
	CommentsEnabled      *bool
	ResponseDefaults     json.RawMessage
	Schedule             EventWrite
	DueAt                *time.Time
	Draft                bool
	OccurredAt           time.Time
}

type Creation struct {
	Repo       CreationRepository
	Documents  *DocumentService
	SealSecret func(uuid.UUID, []byte) ([]byte, error)
}

func validCreation(parent, author uuid.UUID, profile CreationProfile) error {
	if parent == uuid.Nil || author == uuid.Nil || !validCreationTitle(profile.Name) {
		return fmt.Errorf("creation requires a parent, attribution and a display name of 3 to 128 characters: %w", domain.ErrInvalid)
	}
	return nil
}

func validCreationTitle(title string) bool {
	n := utf8.RuneCountInString(strings.TrimSpace(title))
	return n >= 3 && n <= 128
}

func validNewUser(platform, author uuid.UUID, input NewUser) error {
	addr, err := mail.ParseAddress(input.Email)
	if err != nil || addr.Address != input.Email || strings.TrimSpace(input.FirstName) == "" || strings.TrimSpace(input.LastName) == "" {
		return domain.ErrInvalid
	}
	return validCreation(platform, author, input.Profile)
}

func writeUserGraph(ctx context.Context, tx userGraphWriter, id, account, author uuid.UUID, input NewUser) error {
	if err := tx.User(ctx, id, account, author, input); err != nil {
		return err
	}
	// Legacy enables every READ assistant capability for a new user (S:user.service.ts:504-510); absence is disabled.
	return tx.AssistantDefaults(ctx, id)
}

func (s Creation) CreateUser(ctx context.Context, platform, author uuid.UUID, input NewUser) (uuid.UUID, error) {
	input.Email = strings.ToLower(input.Email)
	if err := validNewUser(platform, author, input); err != nil {
		return uuid.Nil, err
	}
	id, account := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		if err := writeUserGraph(ctx, tx, id, account, author, input); err != nil {
			return err
		}
		if input.Service {
			if err := tx.Attribute(ctx, id, author, "service_profile", json.RawMessage("true")); err != nil {
				return err
			}
		}
		for _, role := range input.PlatformRoles {
			if err := tx.Grant(ctx, &credential.Credential{ActorID: id, ResourceID: platform, Role: role, IssuedBy: &author}); err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

func (s Creation) CreateOrganization(ctx context.Context, platform, author uuid.UUID, handle *string, profile CreationProfile) (uuid.UUID, uuid.UUID, error) {
	if err := validCreation(platform, author, profile); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	id, account := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		return tx.Organization(ctx, NewEntity{id, platform, author, "organization", handle, profile}, account, nil)
	})
	return id, account, err
}

func (s Creation) CreateInnovationPack(ctx context.Context, account, author uuid.UUID, input NewPack) (uuid.UUID, error) {
	if err := validCreation(account, author, input.Profile); err != nil {
		return uuid.Nil, err
	}
	id := uuid.Must(uuid.NewV7())
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		return tx.Pack(ctx, NewEntity{id, account, author, "innovation_pack", input.Handle, input.Profile}, input)
	})
	return id, err
}

func (s Creation) CreateVirtualContributor(ctx context.Context, account, aiServer, author uuid.UUID, input NewContributor) (uuid.UUID, error) {
	if err := validCreation(account, author, input.Profile); err != nil {
		return uuid.Nil, err
	}
	if aiServer == uuid.Nil || input.Engine == "" || !json.Valid(input.PersonaConfig) {
		return uuid.Nil, domain.ErrInvalid
	}
	id, persona, knowledge := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		if err := tx.Contributor(ctx, NewEntity{id, account, author, "virtual_contributor", input.Handle, input.Profile}, persona, knowledge, input); err != nil {
			return err
		}
		if input.Marker != "" {
			return tx.Mark(ctx, input.Marker, id)
		}
		return nil
	})
	return id, err
}
