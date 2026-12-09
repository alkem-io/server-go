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

type ActorLifecycleState struct {
	From       AuthorizationEntityType
	Mode       ParkMode
	AllowsMode bool
}

type ActorLifecycleTx interface {
	LifecycleState(context.Context, uuid.UUID, ParkMode) (ActorLifecycleState, error)
	ParkingBlockers(context.Context, uuid.UUID, bool) (DeleteBlockerRows, error)
	CanRestoreActor(context.Context) (bool, error)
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

func (s *ActorLifecycle) Park(ctx context.Context, id uuid.UUID, mode ParkMode) error {
	actor := ActorFrom(ctx)
	return s.Repository.WithActorLifecycle(ctx, func(ctx context.Context, tx ActorLifecycleTx) error {
		state, err := tx.LifecycleState(ctx, id, mode)
		if err != nil {
			return err
		}
		admin := state.Mode != "" || mode == ParkKept
		preflight, err := checkedDeleteBlockers(tx.ParkingBlockers(ctx, id, admin))
		if err != nil {
			return err
		}
		if actor.Requester == id && !actor.Authentication.Fresh {
			return domain.ErrForbidden
		}
		if !state.AllowsMode || state.Mode == ParkScrub && mode == ParkKept {
			return domain.ErrInvalid
		}
		if !preflight.Allowed {
			return domain.ErrConflict
		}
		if state.Mode == mode {
			return nil
		}
		external, err := tx.ParkActor(ctx, id, state, mode, actor.Effective, nil)
		if err != nil {
			return err
		}
		command := lifecycleDelete
		role := audit.InitiatorRole("")
		if admin {
			role = audit.InitiatorPlatformAdmin
		} else if actor.Requester == id {
			role = audit.InitiatorSelf
		}
		if mode == ParkKept {
			command = lifecycleDeactivate
		}
		return appendLifecycle(ctx, tx, id, state, mode, "actor_parked", role, command, external)
	})
}

func (s *ActorLifecycle) Restore(ctx context.Context, id uuid.UUID) error {
	return s.Repository.WithActorLifecycle(ctx, func(ctx context.Context, tx ActorLifecycleTx) error {
		allowed, err := tx.CanRestoreActor(ctx)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		state, err := tx.LifecycleState(ctx, id, ParkKept)
		if err != nil {
			return err
		}
		if state.Mode != ParkKept {
			return domain.ErrInvalid
		}
		external, err := tx.RestoreActor(ctx, id, state)
		if err != nil {
			return err
		}
		return appendLifecycle(ctx, tx, id, state, ParkKept, "actor_restored",
			audit.InitiatorPlatformAdmin, lifecycleReactivate, external)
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
	action string, role audit.InitiatorRole, command string, external *uuid.UUID,
) error {
	entry := &audit.Write{Category: audit.Category(action), Action: action,
		SubjectID: &id, InitiatorRole: role, Outcome: audit.OutcomeCompleted}
	if external != nil {
		entry.Outcome = audit.OutcomeRequested
	}
	operation := "PARK_SCRUB"
	switch command {
	case lifecycleDeactivate:
		operation = "PARK_KEPT"
	case lifecycleReactivate:
		operation = "RESTORE"
	}
	entry.Payload, _ = json.Marshal(struct {
		Mode  string            `json:"mode"`
		From  string            `json:"parked_from"`
		Proof map[string]string `json:"proof"`
	}{string(mode), string(state.From), map[string]string{"source": "intent", "operation": operation}})
	if err := tx.Audit().Append(ctx, entry); err != nil {
		return err
	}
	var events []kind.OutboxEvent
	if external != nil {
		event := lifecycleCommand{ActorID: id, Provider: "kratos", ExternalID: *external, IntentAuditID: entry.ID}
		event.Refs.Actors = []uuid.UUID{id}
		event.Refs.Subjects = []uuid.UUID{id}
		// The lifecycle command contains only typed IDs, strings and slices of IDs.
		payload, _ := json.Marshal(event)
		events = append(events, kind.OutboxEvent{Kind: command, AggregateID: id, Payload: payload})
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
	Consents interface {
		ConsentSessions(context.Context, uuid.UUID) ([]uuid.UUID, error)
		DeleteConsentSession(context.Context, uuid.UUID) error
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
	return c.revokeConsentSessions(ctx, external)
}

func (c *ActorLifecycleConsumer) DeleteProviderIdentity(ctx context.Context, external uuid.UUID) error {
	if err := c.Provider.DeleteIdentity(ctx, external); err != nil {
		return err
	}
	return c.revokeConsentSessions(ctx, external)
}

func (c *ActorLifecycleConsumer) revokeConsentSessions(ctx context.Context, external uuid.UUID) error {
	grants, err := c.Consents.ConsentSessions(ctx, external)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if err := c.Consents.DeleteConsentSession(ctx, grant); err != nil {
			return err
		}
	}
	return nil
}
