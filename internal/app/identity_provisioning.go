package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

// ErrIdentityProvisionRetry rolls back an insert that lost to the same identity provisioned at the same moment.
var ErrIdentityProvisionRetry = errors.New("identity provisioning insert conflict")

// ErrIdentityProvisionConflict means the current binding or matching account is ineligible for this identity.
var ErrIdentityProvisionConflict = fmt.Errorf("permanent identity provisioning conflict: %w", domain.ErrConflict)

var errInvalidRegistrationTraits = errors.New("invalid identity registration traits")

type IdentityProvisionMatch struct {
	BindingState   string
	UserID         *uuid.UUID
	UserStatus     string
	Authoring      bool
	HasLiveBinding bool
}

type IdentityProvisionTx interface {
	userGraphWriter
	IdentityMatch(context.Context, uuid.UUID, string) (IdentityProvisionMatch, error)
	BindIdentity(context.Context, uuid.UUID, uuid.UUID) error
	ProjectRegistration(ctx context.Context, actor uuid.UUID, observed *identity.Identity, initial bool) error
	AppendAudit(context.Context, uuid.UUID, *audit.Write) error
	Enqueue(context.Context, []kind.OutboxEvent) error
}

type IdentityProvisionRepository interface {
	WithIdentityProvision(context.Context, func(context.Context, IdentityProvisionTx) error) error
}

type IdentityProvisioner struct {
	Repository       IdentityProvisionRepository
	Provider         identity.Provider
	Timeout          time.Duration
	CoreServiceActor uuid.UUID
}

func (s IdentityProvisioner) Provision(ctx context.Context, external uuid.UUID) error {
	return s.provision(ctx, external, false)
}

// ProvisionOnce is one Provision attempt: an insert that loses to a concurrent writer returns
// ErrIdentityProvisionRetry instead of trying again, so the caller reads the winner.
func (s IdentityProvisioner) ProvisionOnce(ctx context.Context, external uuid.UUID) error {
	return s.provision(ctx, external, true)
}

func (s IdentityProvisioner) provision(ctx context.Context, external uuid.UUID, once bool) error {
	if s.Repository == nil || s.Provider == nil || s.Timeout <= 0 || external == uuid.Nil {
		return domain.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	for ctx.Err() == nil {
		observed, err := s.observation(ctx, external)
		if err != nil || observed == nil {
			return err
		}
		err = s.Repository.WithIdentityProvision(ctx, func(ctx context.Context, tx IdentityProvisionTx) error {
			match, err := tx.IdentityMatch(ctx, external, observed.Email)
			if err != nil {
				return err
			}
			return s.provisionObserved(ctx, match, tx, observed)
		})
		if once || !errors.Is(err, ErrIdentityProvisionRetry) {
			return err
		}
	}
	return ctx.Err()
}

func (s IdentityProvisioner) observation(ctx context.Context, external uuid.UUID) (*identity.Identity, error) {
	observed, err := s.Provider.Identity(ctx, external)
	if errors.Is(err, domain.ErrNotFound) {
		// An identity deleted before capture never acquires a Core actor.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if observed != nil && observed.ID == external && observed.State == "inactive" {
		return nil, nil
	}
	if observed == nil || observed.ID != external || observed.Email == "" || observed.State != "active" {
		return nil, fmt.Errorf("identity is not an active provisioning subject: %w", domain.ErrInvalid)
	}
	canonical := *observed
	canonical.Email = strings.ToLower(observed.Email)
	return &canonical, nil
}

func (s IdentityProvisioner) provisionObserved(ctx context.Context, match IdentityProvisionMatch, tx IdentityProvisionTx, observed *identity.Identity) error {
	active := match.UserID != nil && match.UserStatus == "active" && !match.Authoring
	if match.BindingState != "" {
		if match.BindingState != "bound" || !active {
			return ErrIdentityProvisionConflict
		}
		return nil
	}
	if match.UserID != nil {
		if !active || match.HasLiveBinding {
			return ErrIdentityProvisionConflict
		}
		if !observed.EmailVerified {
			return nil
		}
		return s.bindRegistration(ctx, tx, *match.UserID, observed, false, true)
	}
	// A password or passkey sign-up becomes a user when its address is verified, so a mistyped address leaves no
	// profile behind; a social sign-up becomes one at once (legacy .build/ory/kratos/kratos.yml:161-178,267-284 and
	// registration.service.ts:73-79 at 29f3090c8). Its creation is that verification: the projection records it as the
	// address becoming verified, which the welcome and the claim follow, where a social sign-up's address arrives verified.
	social := slices.Contains(observed.CredentialTypes, "oidc")
	if !social && !observed.EmailVerified {
		return nil
	}
	actor, err := s.createRegistrationUser(ctx, tx, observed)
	if err != nil {
		return err
	}
	return s.bindRegistration(ctx, tx, actor, observed, true, social)
}

// bindRegistration binds the identity to its user, records the registration and then projects the identity, so a
// sign-up created by its verification reads as registered, then verified; an initial projection records no facts.
func (s IdentityProvisioner) bindRegistration(ctx context.Context, tx IdentityProvisionTx, actor uuid.UUID, observed *identity.Identity, created, initial bool) error {
	if err := tx.BindIdentity(ctx, actor, observed.ID); err != nil {
		return err
	}
	if err := s.recordIdentityProvision(ctx, actor, tx, observed.ID, created); err != nil {
		return err
	}
	return tx.ProjectRegistration(ctx, actor, observed, initial)
}

func (s IdentityProvisioner) createRegistrationUser(ctx context.Context, tx userGraphWriter, observed *identity.Identity) (uuid.UUID, error) {
	input := NewUser{
		Email: observed.Email, FirstName: observed.FirstName, LastName: observed.LastName,
		Profile: CreationProfile{Name: strings.TrimSpace(observed.FirstName + " " + observed.LastName)},
	}
	author := s.CoreServiceActor
	if err := validNewUser(entity.PlatformID, author, input); err != nil {
		return uuid.Nil, fmt.Errorf("%w: %w", errInvalidRegistrationTraits, err)
	}
	actor, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, err
	}
	account, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, err
	}
	return actor, writeUserGraph(ctx, tx, actor, account, author, input)
}

func (s IdentityProvisioner) recordIdentityProvision(ctx context.Context, actor uuid.UUID, tx IdentityProvisionTx, external uuid.UUID, created bool) error {
	payload, err := json.Marshal(struct {
		Identity uuid.UUID `json:"kratos_identity_id"`
	}{Identity: external})
	if err != nil {
		return err
	}
	outcome := audit.OutcomeLinked
	if created {
		outcome = audit.OutcomeCreated
	}
	if err := tx.AppendAudit(ctx, s.CoreServiceActor, &audit.Write{
		Category: audit.CategoryIdentityProvisioning, Action: "provision", SubjectID: &actor,
		InitiatorRole: audit.InitiatorSystem, Outcome: outcome, Payload: payload,
	}); err != nil || !created {
		return err
	}
	type registrationRefs struct {
		Actors   [1]uuid.UUID `json:"actors"`
		Subjects [0]uuid.UUID `json:"subjects"`
	}
	fact, err := json.Marshal(struct {
		Refs       registrationRefs `json:"refs"`
		ActorFacts struct{}         `json:"actor_facts"`
	}{Refs: registrationRefs{Actors: [1]uuid.UUID{actor}}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "identity.registered.v1", AggregateID: actor, Payload: fact}})
}
