package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type ParkMode string

const (
	ParkScrub ParkMode = "scrub"
	ParkKept  ParkMode = "kept"

	lifecycleDeactivate = "identity.deactivate.v1"
	lifecycleDelete     = "identity.delete.v1"
	lifecycleReactivate = "identity.reactivate.v1"
)

type ParkActorRequest struct {
	Mode   ParkMode
	Public bool
}

type ParkingRefusal struct {
	Code, Message string
}

func (e *ParkingRefusal) Error() string { return e.Message }

var ErrActorRestoreUnavailable = &ParkingRefusal{Code: "RESTORE_NOT_AVAILABLE", Message: "Actor restoration is not available yet."}

type ActorLifecycleState struct {
	From                     AuthorizationEntityType
	Mode                     ParkMode
	AllowsMode, ParkedParent bool
	AdminPrivilege           AuthorizationPrivilege
	LiveAccount              *uuid.UUID
	PairedAccount            uuid.UUID
}

func (s ActorLifecycleState) isUserOrOrganization() bool {
	return s.From == "user" || s.From == "organization"
}

func (s ActorLifecycleState) validateParkingRequest(id uuid.UUID, actor ActorContext, request ParkActorRequest) error {
	self := actor.Requester == id
	switch {
	case self && s.From != "guest" && !actor.Authentication.Fresh: // a guest has no provider sign-in to refresh
		return &ParkingRefusal{Code: "SESSION_REFRESH_REQUIRED", Message: "refresh your session before deleting your account"}
	case self && request.Mode == ParkKept && s.isUserOrOrganization():
		return domain.ErrForbidden
	case request.Public && request.Mode == ParkScrub && !s.isUserOrOrganization():
		return &ParkingRefusal{Code: "SCRUB_NOT_AVAILABLE", Message: "Data removal is not available for this actor type."}
	case !s.AllowsMode || s.Mode == ParkScrub && request.Mode == ParkKept:
		return domain.ErrInvalid
	default:
		return nil
	}
}

type ActorLifecycleTx interface {
	LifecycleState(context.Context, uuid.UUID, ParkMode) (ActorLifecycleState, error)
	ParkingBlockers(context.Context, uuid.UUID, bool) (DeleteBlockerRows, error)
	CanRestoreActor(context.Context, AuthorizationPrivilege) (bool, error)
	ParkVirtualContributors(context.Context, []uuid.UUID, *uuid.UUID) error
	ScrubVirtualContributors(context.Context, []uuid.UUID, *uuid.UUID) error
	ParkActor(context.Context, uuid.UUID, ActorLifecycleState, ParkMode, uuid.UUID, *string) (*uuid.UUID, error)
	RestoreActor(context.Context, uuid.UUID, ActorLifecycleState) (*uuid.UUID, error)
	Audit() audit.Repository
	Enqueue(context.Context, []kind.OutboxEvent) error
}

type ActorLifecycle struct {
	Repository interface {
		WithActorLifecycle(context.Context, func(context.Context, ActorLifecycleTx) error) error
	}
}

func (s *ActorLifecycle) Park(ctx context.Context, id uuid.UUID, request ParkActorRequest) error {
	actor, mode := ActorFrom(ctx), request.Mode
	return s.Repository.WithActorLifecycle(ctx, func(ctx context.Context, tx ActorLifecycleTx) error {
		state, err := tx.LifecycleState(ctx, id, mode)
		if err != nil {
			return err
		}
		admin := state.Mode != "" || state.isUserOrOrganization() && mode == ParkKept
		preflight, err := checkedDeleteBlockers(tx.ParkingBlockers(ctx, id, admin))
		if err != nil {
			return err
		}
		if err := state.validateParkingRequest(id, actor, request); err != nil {
			return err
		}
		if !preflight.Allowed {
			return &ParkingRefusal{Code: "ACCOUNT_DELETION_BLOCKED", Message: "actor deletion is blocked"}
		}
		if state.Mode == mode {
			return nil
		}
		if state.From == "virtual_contributor" && state.Mode == "" {
			if mode == ParkScrub {
				return tx.ScrubVirtualContributors(ctx, []uuid.UUID{id}, nil)
			}
			return tx.ParkVirtualContributors(ctx, []uuid.UUID{id}, nil)
		}
		external, err := tx.ParkActor(ctx, id, state, mode, actor.Effective, nil)
		if err != nil {
			return err
		}
		return appendLifecycle(ctx, tx, id, state, mode, "actor_parked", external)
	})
}

func (s *ActorLifecycle) Restore(ctx context.Context, id uuid.UUID) error {
	return s.Repository.WithActorLifecycle(ctx, func(ctx context.Context, tx ActorLifecycleTx) error {
		state, err := tx.LifecycleState(ctx, id, ParkKept)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrForbidden
		}
		if err != nil {
			return err
		}
		allowed, err := tx.CanRestoreActor(ctx, state.AdminPrivilege)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if state.Mode != ParkKept || state.From == "guest" {
			return domain.ErrInvalid
		}
		external, err := tx.RestoreActor(ctx, id, state)
		if err != nil {
			return err
		}
		return appendLifecycle(ctx, tx, id, state, ParkKept, "actor_restored", external)
	})
}

type lifecycleCommand struct {
	ActorID       uuid.UUID `json:"actor_id"`
	Provider      string    `json:"provider"`
	ExternalID    uuid.UUID `json:"external_id"`
	IntentAuditID uuid.UUID `json:"intent_audit_id"`
	Refs          struct {
		Actors   []uuid.UUID `json:"actors"`
		Subjects []uuid.UUID `json:"subjects"`
	} `json:"refs"`
}

const ActorLifecycleHandlerName = "identity.lifecycle"

func appendLifecycle(ctx context.Context, tx ActorLifecycleTx, id uuid.UUID, state ActorLifecycleState, mode ParkMode,
	action string, external *uuid.UUID,
) error {
	role := audit.InitiatorRole("")
	switch {
	case action == "actor_restored":
		role = audit.InitiatorPlatformAdmin
	case state.Mode != "":
		role = audit.InitiatorPlatformAdmin
	case ActorFrom(ctx).Requester == id:
		role = audit.InitiatorSelf
	}
	entry := ActorLifecycleAudit(state.From, mode, action, external != nil)
	entry.SubjectID, entry.InitiatorRole = &id, role
	if err := tx.Audit().Append(ctx, entry); err != nil {
		return err
	}
	var events []kind.OutboxEvent
	if external != nil {
		events = append(events, ActorIdentityLifecycleEvent(id, *external, entry.ID, action))
	}
	// Administrators are notified once for a live user's removal, including a kept park.
	if state.Mode == "" && entity.Type(state.From) == entity.TypeUser {
		type removalRefs struct {
			Actors   [0]uuid.UUID `json:"actors"`
			Subjects [1]uuid.UUID `json:"subjects"`
		}
		payload, _ := json.Marshal(struct {
			RemovedUserID uuid.UUID   `json:"removed_user_id"`
			OperatorID    uuid.UUID   `json:"operator_id"`
			Refs          removalRefs `json:"refs"`
		}{RemovedUserID: id, OperatorID: ActorFrom(ctx).Requester, Refs: removalRefs{Subjects: [1]uuid.UUID{id}}})
		events = append(events, kind.OutboxEvent{Kind: "identity.user_profile_removed.v1", AggregateID: entity.PlatformID, Payload: payload})
	}
	if err := tx.Enqueue(ctx, events); err != nil {
		return err
	}
	return EntityChanged(ctx, tx, id) // a parked actor leaves the search index, a restored one returns to it
}

// ActorIdentityLifecycleEvent ties the provider command to the durable parking intent.
func ActorIdentityLifecycleEvent(actor, external, intent uuid.UUID, action string) kind.OutboxEvent {
	command := lifecycleDelete
	if action == "actor_restored" {
		command = lifecycleReactivate
	}
	event := lifecycleCommand{ActorID: actor, Provider: "kratos", ExternalID: external, IntentAuditID: intent}
	event.Refs.Actors = []uuid.UUID{actor}
	event.Refs.Subjects = []uuid.UUID{actor}
	payload, _ := json.Marshal(event)
	return kind.OutboxEvent{Kind: command, AggregateID: actor, Payload: payload}
}

func ActorLifecycleAudit(from AuthorizationEntityType, mode ParkMode, action string, linked bool) *audit.Write {
	entry := &audit.Write{Category: audit.Category(action), Action: action, Outcome: audit.OutcomeCompleted}
	if linked {
		entry.Outcome = audit.OutcomeRequested
	}
	operation := "PARK_SCRUB"
	switch {
	case action == "actor_restored":
		operation = "RESTORE"
	case mode == ParkKept:
		operation = "PARK_KEPT"
	}
	entry.Payload, _ = json.Marshal(struct {
		Mode  string            `json:"mode"`
		From  string            `json:"parked_from"`
		Proof map[string]string `json:"proof"`
	}{string(mode), string(from), map[string]string{"source": "intent", "operation": operation}})
	return entry
}

type ActorLifecycleConsumer struct {
	CoreServiceActor      uuid.UUID
	RevokeBrowserSessions func(context.Context, uuid.UUID) error
	Repository            interface {
		IsCurrentLifecycleCommand(context.Context, uuid.UUID, uuid.UUID) (bool, error)
		CompleteLifecycleCommand(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	}
	Provider interface {
		SetIdentityActive(context.Context, uuid.UUID, bool) error
		DeleteIdentity(context.Context, uuid.UUID) error
		InvalidateSessions(context.Context, uuid.UUID) error
	}
	Hydra interface {
		ConsentSessions(context.Context, uuid.UUID) ([]uuid.UUID, error)
		DeleteConsentSession(context.Context, uuid.UUID) error
		DeleteLoginSessions(context.Context, uuid.UUID) error
	}
}

func (c *ActorLifecycleConsumer) Handle(ctx context.Context, message OutboxMessage) error {
	var command lifecycleCommand
	if err := json.Unmarshal(message.Payload, &command); err != nil {
		return fmt.Errorf("decode identity lifecycle command: %w", err)
	}
	if command.ActorID != message.AggregateID || command.Provider != "kratos" {
		return domain.ErrInvalid
	}
	current, err := c.Repository.IsCurrentLifecycleCommand(ctx, command.ActorID, command.IntentAuditID)
	if err != nil || !current {
		return err
	}
	var browserErr error
	if message.Kind == lifecycleDelete && c.RevokeBrowserSessions != nil {
		browserErr = c.RevokeBrowserSessions(ctx, command.ExternalID)
	}
	if err := errors.Join(browserErr, c.applyProviderLifecycle(ctx, message.Kind, command.ExternalID)); err != nil {
		return err
	}
	return c.Repository.CompleteLifecycleCommand(ctx, command.ActorID, command.IntentAuditID, c.CoreServiceActor)
}

func (c *ActorLifecycleConsumer) applyProviderLifecycle(ctx context.Context, intent string, external uuid.UUID) error {
	switch intent {
	case lifecycleDelete:
		return c.DeleteProviderIdentity(ctx, external)
	case lifecycleDeactivate:
		if err := c.Provider.SetIdentityActive(ctx, external, false); err != nil {
			return err
		}
		if err := c.Provider.InvalidateSessions(ctx, external); err != nil {
			return err
		}
	case lifecycleReactivate:
		return c.Provider.SetIdentityActive(ctx, external, true)
	default:
		return domain.ErrInvalid
	}
	return c.RevokeProviderSessions(ctx, external)
}

func (c *ActorLifecycleConsumer) DeleteProviderIdentity(ctx context.Context, external uuid.UUID) error {
	if err := c.Provider.DeleteIdentity(ctx, external); err != nil {
		return err
	}
	return c.RevokeProviderSessions(ctx, external)
}

func (c *ActorLifecycleConsumer) RevokeProviderSessions(ctx context.Context, external uuid.UUID) error {
	grants, err := c.Hydra.ConsentSessions(ctx, external)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if err := c.Hydra.DeleteConsentSession(ctx, grant); err != nil {
			return err
		}
	}
	// A remembered Hydra session would skip sign-in after the Kratos session ends.
	return c.Hydra.DeleteLoginSessions(ctx, external)
}
