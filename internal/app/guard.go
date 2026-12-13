package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

var ErrActorUnbound = errors.New("actor context is unbound")

// Guard reads authorization decisions for the bound subject.
type Guard interface {
	CheckPrivilege(ctx context.Context, subject, target uuid.UUID, privilege credential.Privilege) (bool, error)
	// CheckPrivileges returns one answer for every target and privilege in the supplied order, targets first.
	CheckPrivileges(ctx context.Context, subject uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error)
}

// AuthzGuard consumes fresh database decisions in the caller's bound scope.
type AuthzGuard struct {
	Access credential.AccessReader
	Logger *zap.Logger
}

func (g *AuthzGuard) CheckPrivilege(ctx context.Context, subject, target uuid.UUID, privilege credential.Privilege) (bool, error) {
	answers, err := g.CheckPrivileges(ctx, subject, []uuid.UUID{target}, []credential.Privilege{privilege})
	if err != nil {
		return false, err
	}
	if len(answers) != 1 {
		return false, fmt.Errorf("got %d authorization answers for one question", len(answers))
	}
	return answers[0], nil
}

func (g *AuthzGuard) CheckPrivileges(ctx context.Context, subject uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	actor := ActorFrom(ctx)
	if actor.Requester == uuid.Nil || subject == uuid.Nil || subject != actor.Effective {
		RequestLogger(ctx).Error("unbound actor context", zap.String("query", "AuthzGuard"), zap.Error(ErrActorUnbound))
		return nil, ErrActorUnbound
	}
	answers, err := g.Access.Decide(ctx, subject, targets, privileges)
	if err != nil {
		g.Logger.Error("authz verdict failed",
			zap.String("actorID", subject.String()),
			zap.Int("targetCount", len(targets)),
			zap.Error(err))
		return nil, fmt.Errorf("authorization verdict for %s: %w", subject, err)
	}
	return answers, nil
}

// checkVisibleAction applies the action's existence mask after one batch of decisions.
func checkVisibleAction(ctx context.Context, guard Guard, target uuid.UUID, privilege credential.Privilege, also ...credential.Privilege) ([]bool, error) {
	privileges := append([]credential.Privilege{credential.PrivilegeRead(), privilege}, also...)
	answers, err := guard.CheckPrivileges(ctx, VerdictActor(ctx), []uuid.UUID{target}, privileges)
	if err != nil {
		return nil, err
	}
	if len(answers) != len(privileges) {
		return nil, fmt.Errorf("action %s on %s received %d authorization answers", privilege, target, len(answers))
	}
	if !answers[0] {
		return nil, fmt.Errorf("action %s on %s: %w", privilege, target, domain.ErrNotFound)
	}
	if !answers[1] {
		return nil, fmt.Errorf("action %s on %s: %w", privilege, target, domain.ErrForbidden)
	}
	return answers[2:], nil
}
