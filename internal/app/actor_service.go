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
	HandleRenameRequires(ctx context.Context, id uuid.UUID, handle string) (required []string, changingSubspace, changing bool, err error)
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
	Settings   *SettingsService // the service-profile marker's one write path
}

// UpdateActor patches an actor's own profile/identity/handle/tags. UPDATE on
// the actor, a handle also its type's handle_rename_requires (UPDATE_NAMEID); email/kratos id are read-only here and
// never in Fields.
// The service-profile marker is written through SettingsService, asked on the platform and audited; alone (a resent stored handle
// is no change) it asks nothing of the actor, beside other changes it is written with them, in one transaction, once they are admitted
// (legacy user.resolver.mutations.ts:41-95).
func (s *ActorService) UpdateActor(ctx context.Context, in UpdateActorInput) error {
	var renames []string
	var changingSubspace bool
	if in.Handle != nil { // before the marker is taken: the stored handle is no change, so the marker may still be alone
		required, subspace, changing, err := s.Repo.HandleRenameRequires(ctx, in.ID, *in.Handle)
		if err != nil {
			return err
		}
		if changing {
			renames, changingSubspace = required, subspace
		} else {
			in.Handle = nil // the stored handle is no rename and is not written, so a rename committed meanwhile stands
		}
	}
	marker, alone, err := takeMarker(&in)
	if err != nil {
		return err
	}
	if alone {
		_, err := s.Settings.SetSetting(ctx, in.ID, "core", "service_profile", marker)
		return err
	}
	admitted, declared, err := admitAttributes(ctx, s.Attributes, in.ID, in.Facets)
	if err != nil {
		return err
	}
	declared = append(declared, renames...)
	also := make([]credential.Privilege, 0, len(declared))
	var undeclared []string
	for _, label := range declared {
		privilege, parseErr := credential.ParsePrivilege(label)
		if parseErr != nil {
			undeclared = append(undeclared, label)
			continue
		}
		also = append(also, privilege)
	}
	answers, err := checkVisibleAction(ctx, s.Guard, in.ID, credential.PrivilegeUpdate(), also...)
	rule := privilegeUpdate // the privilege that refused
	switch {
	case err != nil:
	// No one holds a privilege the schema does not declare, so a write under one is denied once the actor is visible.
	case len(undeclared) > 0:
		rule = undeclared[0]
		err = fmt.Errorf("attribute write under an undeclared privilege: %w", domain.ErrForbidden)
	case slices.Contains(answers, false):
		rule = also[slices.Index(answers, false)].String()
		err = fmt.Errorf("attribute write on %s: %w", in.ID, domain.ErrForbidden)
	}
	if err != nil { // a marker change refused with the rest of its update is a refused marker change too
		return s.Settings.refusedServiceProfile(ctx, in.ID, marker, rule, err)
	}
	if err := checkSubspaceHandle(in.Handle, changingSubspace); err != nil {
		return err
	}
	in.Facets, in.Author = admitted, ActorFrom(ctx).Effective
	if marker != nil {
		return s.Settings.serviceProfile(ctx, in.ID, marker, &in)
	}
	return s.Repo.UpdateActor(ctx, in)
}

// takeMarker removes the service-profile marker facet from an update, reporting whether it was the only change. A second
// marker facet is refused: it would otherwise be written as a plain facet beside the audited one.
func takeMarker(in *UpdateActorInput) (json.RawMessage, bool, error) {
	marker := func(a AttributeInput) bool { return a.Namespace == "core" && a.Name == "service_profile" }
	i := slices.IndexFunc(in.Facets, marker)
	if i < 0 {
		return nil, false, nil
	}
	value := in.Facets[i].Value
	in.Facets = slices.Delete(slices.Clone(in.Facets), i, i+1)
	if slices.ContainsFunc(in.Facets, marker) {
		return nil, false, &ValidationError{Message: "the service-profile marker is given more than once", Cause: domain.ErrInvalid}
	}
	p := in.Profile
	return value, (p == nil || p.DisplayName == nil && p.Tagline == nil && p.Description == nil && p.Location == nil) &&
		in.Handle == nil && in.Tags == nil && len(in.Fields) == 0 && len(in.Facets) == 0, nil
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
