package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type EmailApprover struct {
	Name         string  `json:"name"`
	Role         string  `json:"role"`
	Organization *string `json:"organization,omitempty"`
}

type EmailChangeDetails struct {
	OldEmail      string         `json:"old_email,omitempty"`
	NewEmail      string         `json:"new_email"`
	Reason        string         `json:"reason,omitempty"`
	Approver      *EmailApprover `json:"approver,omitempty"`
	OutcomeDetail string         `json:"outcome_detail,omitempty"`
}

type emailChangeAddresses struct {
	OldEmail string `json:"old_email"`
	NewEmail string `json:"new_email"`
}

type emailCompletionFact struct {
	Refs struct {
		Actors   []uuid.UUID `json:"actors"`
		Subjects []uuid.UUID `json:"subjects"`
	} `json:"refs"`
	ActorFacts  map[uuid.UUID]emailChangeAddresses `json:"actor_facts"`
	Correlation uuid.UUID                          `json:"correlation_id"`
	Approver    *EmailApprover                     `json:"approver"`
	Reason      string                             `json:"reason"`
}

// CompleteEmailChangeLocked consumes one durable requested correlation in the identity write transaction.
func CompleteEmailChangeLocked(ctx context.Context, tx IdentityProjectionTx, correlation uuid.UUID, read func(context.Context) (*identity.Identity, error)) (bool, error) {
	if correlation == uuid.Nil || read == nil {
		return false, domain.ErrInvalid
	}
	requested, err := tx.Audit().FindByID(ctx, correlation)
	if err != nil {
		return false, err
	}
	details, err := emailCompletionDetails(requested, correlation)
	if err != nil {
		return false, err
	}
	completed, err := tx.Audit().HasOutcome(ctx, audit.CategoryEmailChange, "email_change", correlation, audit.OutcomeCompleted)
	if err != nil || completed {
		return false, err
	}
	unfinished, err := tx.UnfinishedEmailChange(ctx)
	if err != nil {
		return false, err
	}
	if unfinished == nil {
		return false, domain.ErrInvalid
	}
	if *unfinished != correlation {
		return false, domain.ErrConflict
	}
	if err := (IdentityProjector{}).ProjectLocked(ctx, tx, func(ctx context.Context) (*identity.Identity, error) {
		return readConfirmedEmailCompletion(ctx, read, details.NewEmail)
	}, false); err != nil {
		return false, err
	}
	projected, err := tx.IdentityProjection(ctx)
	if err != nil {
		return false, err
	}
	if projected.ActorID != *requested.SubjectID {
		return false, domain.ErrInvalid
	}
	completedEntry := requested.Write
	completedEntry.ID, completedEntry.Outcome = uuid.Nil, audit.OutcomeCompleted
	actor := ActorFrom(ctx)
	actor.Requester, actor.Effective = *requested.InitiatorID, requested.EffectiveActorID
	ctx = WithActor(ctx, actor)
	if err := tx.Audit().Append(ctx, &completedEntry); err != nil {
		return false, err
	}
	fact := emailCompletionFact{Correlation: correlation, Approver: details.Approver, Reason: details.Reason}
	fact.Refs.Actors = []uuid.UUID{*requested.SubjectID, *requested.InitiatorID}
	fact.Refs.Subjects = []uuid.UUID{*requested.SubjectID}
	fact.ActorFacts = map[uuid.UUID]emailChangeAddresses{*requested.SubjectID: {OldEmail: details.OldEmail, NewEmail: details.NewEmail}}
	payload, err := json.Marshal(fact)
	if err != nil {
		return false, err
	}
	err = tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "identity.email_changed.v1", AggregateID: *requested.SubjectID, Payload: payload}})
	return err == nil, err
}

func readConfirmedEmailCompletion(ctx context.Context, read func(context.Context) (*identity.Identity, error), email string) (*identity.Identity, error) {
	observed, err := read(ctx)
	if err != nil {
		return nil, err
	}
	if observed == nil || observed.Email != email || !observed.EmailVerified {
		return nil, fmt.Errorf("email completion is not confirmed: %w", domain.ErrConflict) // an address the provider holds unverified is not the person's yet
	}
	return observed, nil
}

func emailCompletionDetails(requested *audit.Entry, correlation uuid.UUID) (EmailChangeDetails, error) {
	var details EmailChangeDetails
	if requested.Category != audit.CategoryEmailChange || requested.Action != "email_change" || requested.Outcome != audit.OutcomeRequested ||
		requested.EffectiveActorID == uuid.Nil ||
		requested.CorrelationID == nil || *requested.CorrelationID != correlation {
		return details, domain.ErrInvalid
	}
	for _, actor := range []*uuid.UUID{requested.SubjectID, requested.InitiatorID} {
		if actor == nil || *actor == uuid.Nil {
			return details, domain.ErrInvalid
		}
	}
	return emailCompletionPayload(requested.Payload)
}

func emailCompletionPayload(payload json.RawMessage) (EmailChangeDetails, error) {
	var details EmailChangeDetails
	if json.Unmarshal(payload, &details) != nil || details.OutcomeDetail == "identity_unavailable" {
		return details, domain.ErrInvalid
	}
	return details, nil
}
