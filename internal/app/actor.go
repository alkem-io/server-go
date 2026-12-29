// Package app hosts the application services: orchestration between inbound
// adapters (GraphQL) and the domain. Resolvers MUST NOT reach repositories
// directly — everything routes through this package.
package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// ActorContext retains the authenticated requester and the effective actor for one request.
// Set by the auth middleware; consumed by services and the
// guard. KratosID is the identity-provider subject: the session's sub on the
// cookie path, the token's sub on the bearer path (Hydra subject IS the
// Kratos identity); Nil on the dev-token and anonymous paths.
type ActorContext struct {
	Requester      uuid.UUID
	Effective      uuid.UUID
	Anonymous      bool
	KratosID       uuid.UUID
	Authentication SessionInfo
	VerifiedEmail  string
}

type SessionInfo struct {
	AuthenticatedAt  *time.Time `json:"authenticatedAt,omitempty"`
	Authenticated    bool       `json:"authenticated"`
	IssuedAt         *time.Time `json:"issuedAt"`
	Fresh            bool       `json:"fresh"`
	AuthMethods      []string   `json:"authMethods"`
	AAL2             bool       `json:"aal2,omitempty"`
	SecondFactorWays *int       `json:"secondFactorWays,omitempty"`
	// SignedInAt is the original sign-in instant a support second-factor reset cuts off; a credential without one is
	// refused once the account has a cutoff.
	SignedInAt *time.Time `json:"-"`
	// Device is the Matrix device a device-bound bearer was granted for; a push registration made with it lives and
	// dies with that device (#270).
	Device *MatrixDevice `json:"device,omitempty"`
}

// MatrixDevice is a device-bound token's device scope and grant family, the pair its core/matrix_device row records.
type MatrixDevice struct {
	ID     string    `json:"id"`
	Family uuid.UUID `json:"family"`
}

type actorCtxKey struct{}

func WithActor(ctx context.Context, a ActorContext) context.Context {
	if a.Anonymous {
		a.Requester, a.Effective = entity.AnonymousActorID, entity.AnonymousActorID
	}
	return context.WithValue(ctx, actorCtxKey{}, a)
}

// ActorFrom returns the explicitly bound request actor; absent context stays unbound.
func ActorFrom(ctx context.Context) ActorContext {
	if a, ok := ctx.Value(actorCtxKey{}).(ActorContext); ok {
		return a
	}
	return ActorContext{}
}

// VerdictActor maps the request actor to the uuid the verdict functions
// expect: anonymous requests evaluate AS the anonymous group actor (DN§11).
func VerdictActor(ctx context.Context) uuid.UUID {
	a := ActorFrom(ctx)
	if a.Anonymous {
		return entity.AnonymousActorID
	}
	return a.Effective
}

type ActorAdmissionRepository interface {
	AdmitActor(context.Context, uuid.UUID, *uuid.UUID, bool) ([]SecondFactorSetting, error)
	AdmitLinkedActor(context.Context, uuid.UUID) (LinkedIdentity, bool, error)
}

type ActorResolver struct {
	Actors interface {
		ActorAdmissionRepository
		ReadSecondFactorSettings(context.Context, uuid.UUID) ([]SecondFactorSetting, error)
	}
}

func (r *ActorResolver) Resolve(ctx context.Context, actorID, kratosID uuid.UUID) (ActorContext, error) {
	if actorID == uuid.Nil {
		return ActorContext{}, ErrUnauthenticated
	}
	actor := ActorContext{Requester: actorID, Effective: actorID, KratosID: kratosID}
	var subject *uuid.UUID
	if kratosID != uuid.Nil {
		subject = &kratosID
	}
	proof := ActorFrom(ctx).Authentication
	covering := subject != nil && proof.Authenticated && (!proof.AAL2 || secondWayNeeded(proof))
	settings, err := r.Actors.AdmitActor(ctx, actorID, subject, covering)
	if errors.Is(err, domain.ErrNotFound) {
		return ActorContext{}, ErrUnauthenticated
	}
	if err != nil {
		return ActorContext{}, fmt.Errorf("admit actor: %w", err)
	}
	if covering {
		requirement, err := evaluateSecondFactor(settings, proof)
		if err != nil {
			return ActorContext{}, err
		}
		if requirement.RefusedAt(time.Now()) {
			return ActorContext{}, ErrSecondFactorRequired
		}
	}
	return actor, nil
}
