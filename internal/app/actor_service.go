package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// ActorRepository writes actor profiles, labels and link cleanup in one transaction per intent.
type ActorRepository interface {
	UpdateActor(ctx context.Context, in UpdateActorInput) error
	HandleRenameRequires(ctx context.Context, id uuid.UUID) ([]string, error)
	SetLabels(ctx context.Context, in SetLabelsInput) error
	LinkOwner(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	DeleteLink(ctx context.Context, id, owner uuid.UUID) error
}

type LinkInput struct {
	Owner              uuid.UUID
	ID, File           *uuid.UUID
	Role, URI          string
	Title, Description *string
	SortOrder          *int
}

type LinkRepository interface {
	linkDeletion
	UpsertLinks(ctx context.Context, owner uuid.UUID, links ...LinkInput) error
}

type LinkTransactor interface {
	WithLinks(context.Context, func(context.Context, LinkRepository, Guard) error) error
}

type LinkService struct{ Tx LinkTransactor }

func (s *LinkService) Upsert(ctx context.Context, in LinkInput) error {
	return s.Tx.WithLinks(ctx, func(ctx context.Context, repo LinkRepository, guard Guard) error {
		if _, err := checkVisibleAction(ctx, guard, in.Owner, credential.PrivilegeUpdate()); err != nil {
			return err
		}
		return repo.UpsertLinks(ctx, in.Owner, in)
	})
}

func (s *LinkService) Delete(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var owner uuid.UUID
	err := s.Tx.WithLinks(ctx, func(ctx context.Context, repo LinkRepository, guard Guard) error {
		var err error
		owner, err = deleteLink(ctx, repo, guard, id)
		return err
	})
	return owner, err
}

type linkDeletion interface {
	LinkOwner(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	DeleteLink(ctx context.Context, id, owner uuid.UUID) error
}

// ProfilePatch patches a profile: a nil field is left unchanged (null does not clear).
type ProfilePatch struct {
	DisplayName *string
	Tagline     *string
	Description *string
	Location    json.RawMessage
}

type UpdateActorInput struct {
	ID      uuid.UUID
	Profile *ProfilePatch
	Handle  *string
	Tags    []string // nil = leave; non-nil (incl empty) = replace core.tags
	Fields  map[string]any
	Facets  []AttributeInput // admitted by UpdateActor: normalized values of declared attribute rows
	Author  uuid.UUID
}

type SetLabelsInput struct {
	Entity    uuid.UUID
	ChoiceSet *uuid.UUID
	Name      *string
	Values    []string
}

type ActorService struct {
	Repo       ActorRepository
	Guard      Guard
	Attributes AttributeAdmission
}

// UpdateActor patches an actor's own profile/identity/handle/tags. UPDATE on
// the actor, a handle also its type's handle_rename_requires (UPDATE_NAMEID); email/kratos id are read-only here and
// never in Fields.
func (s *ActorService) UpdateActor(ctx context.Context, in UpdateActorInput) error {
	admitted, declared, err := admitAttributes(ctx, s.Attributes, in.ID, in.Facets)
	if err != nil {
		return err
	}
	if in.Handle != nil {
		required, err := s.Repo.HandleRenameRequires(ctx, in.ID)
		if err != nil {
			return err
		}
		declared = append(declared, required...)
	}
	also := make([]credential.Privilege, 0, len(declared))
	undeclared := false
	for _, label := range declared {
		privilege, parseErr := credential.ParsePrivilege(label)
		if parseErr != nil {
			undeclared = true
			continue
		}
		also = append(also, privilege)
	}
	answers, err := checkVisibleAction(ctx, s.Guard, in.ID, credential.PrivilegeUpdate(), also...)
	if err != nil {
		return err
	}
	// No one holds a privilege the schema does not declare, so a write under one is denied once the actor is visible.
	if undeclared {
		return fmt.Errorf("attribute write under an undeclared privilege: %w", domain.ErrForbidden)
	}
	if slices.Contains(answers, false) {
		return fmt.Errorf("attribute write on %s: %w", in.ID, domain.ErrForbidden)
	}
	in.Facets, in.Author = admitted, ActorFrom(ctx).Effective
	return s.Repo.UpdateActor(ctx, in)
}

// SetLabels replaces an entity's values for one choice set (tags/skills/keywords
// by name, or an explicit owner-local choice set). UPDATE on the owner entity.
func (s *ActorService) SetLabels(ctx context.Context, in SetLabelsInput) error {
	if in.ChoiceSet == nil && in.Name == nil {
		return &ValidationError{Message: "setLabels needs a choice set or name", Cause: domain.ErrInvalid}
	}
	if _, err := checkVisibleAction(ctx, s.Guard, in.Entity, credential.PrivilegeUpdate()); err != nil {
		return err
	}
	return s.Repo.SetLabels(ctx, in)
}

// DeleteLink removes a link/reference by id and returns its owner for re-read.
// UPDATE on the owner; a missing link (or one whose owner the caller cannot read)
// masks as NOT_FOUND via the guard's two-tier rule.
func (s *ActorService) DeleteLink(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	return deleteLink(ctx, s.Repo, s.Guard, id)
}

func deleteLink(ctx context.Context, repo linkDeletion, guard Guard, id uuid.UUID) (uuid.UUID, error) {
	owner, err := repo.LinkOwner(ctx, id)
	if err != nil {
		return uuid.Nil, err
	}
	if _, err := checkVisibleAction(ctx, guard, owner, credential.PrivilegeUpdate()); err != nil {
		return uuid.Nil, err
	}
	if err := repo.DeleteLink(ctx, id, owner); err != nil {
		return uuid.Nil, err
	}
	return owner, nil
}
