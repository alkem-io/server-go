package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// ActingIdentity is an admitted acting pair. ViaGrant: admitted by an explicit act-as grant rather than an acts_for role;
// RevealPerformer is that grant's attribution choice, so AttributedActor stamps the requester instead of the effective.
type ActingIdentity struct {
	Requester       uuid.UUID
	Effective       uuid.UUID
	ViaGrant        bool
	RevealPerformer bool
}

// Attributed is who the application stamps on what this pair writes (creator, sender, activity): structural agency
// writes as the effective actor; an explicit grant follows its reveal-performer choice (DELEGATION, one mechanism).
func (a ActingIdentity) Attributed() uuid.UUID {
	if a.ViaGrant && a.RevealPerformer {
		return a.Requester
	}
	return a.Effective
}

type ActorDelegationRepository interface {
	// ActorMayActAs admits the pair and returns its attribution, or domain.ErrForbidden.
	ActorMayActAs(context.Context, uuid.UUID, uuid.UUID) (ActingIdentity, error)
}

// ResolveActingIdentity admits the request's authenticated requester acting for subject (nil: itself), in one call. R
// is the request's own binding, never an argument: the repository refuses a context not bound as (R, R).
func ResolveActingIdentity(ctx context.Context, repository ActorDelegationRepository, subject *uuid.UUID) (ActingIdentity, error) {
	actor := ActorFrom(ctx)
	effective := actor.Requester
	if subject != nil {
		effective = *subject
	}
	if actor.Anonymous || actor.Requester == uuid.Nil || effective == uuid.Nil {
		return ActingIdentity{}, domain.ErrForbidden
	}
	return repository.ActorMayActAs(ctx, actor.Requester, effective)
}

// ActAs binds an admitted pair to one intent's context: its transaction evaluates as Effective (narrowed by the
// grant's mask in the evaluator) and stamps AttributedActor; the audit and outbox carriers record Requester themselves.
// A pair admitted for another requester, or an anonymous request, is refused, so no intent runs under the wrong pair.
func ActAs(ctx context.Context, identity ActingIdentity) (context.Context, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || identity.Requester != actor.Requester || identity.Effective == uuid.Nil {
		return nil, ErrActorUnbound
	}
	actor.Effective = identity.Effective
	return context.WithValue(WithActor(ctx, actor), attributedKey{}, identity), nil
}

type attributedKey struct{}

// AttributedActor is the actor a write stamps as creator, sender or activity actor (BRIEF-act-as-v6 M3): the bound
// pair's attribution while its binding is current, otherwise the verdict actor.
func AttributedActor(ctx context.Context) uuid.UUID {
	actor := ActorFrom(ctx)
	if identity, ok := ctx.Value(attributedKey{}).(ActingIdentity); ok && !actor.Anonymous &&
		identity.Requester == actor.Requester && identity.Effective == actor.Effective {
		return identity.Attributed()
	}
	return VerdictActor(ctx)
}
