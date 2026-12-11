package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func (r *credentialRepo) Decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	labels := make([]string, len(privileges))
	for i, privilege := range privileges {
		labels[i] = privilege.String()
	}
	return r.decide(ctx, actorID, targets, labels)
}

func (r *credentialRepo) HasPrivilege(ctx context.Context, actorID, targetID uuid.UUID, privilege credential.Privilege) (bool, error) {
	allowed, err := r.decide(ctx, actorID, []uuid.UUID{targetID}, []string{privilege.String()})
	if err != nil {
		return false, err
	}
	return allowed[0], nil
}

func (r *credentialRepo) decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []string) ([]bool, error) {
	if actorID == uuid.Nil || actorID != app.ActorFrom(ctx).Effective {
		return nil, app.ErrActorUnbound
	}
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]bool, error) {
		answers, err := bound.q.DecideAccess(ctx, sqlc.DecideAccessParams{Targets: targets, Privileges: privileges})
		if err != nil {
			return nil, mapErr(err)
		}
		if expected := len(targets) * len(privileges); len(answers) != expected {
			return nil, fmt.Errorf("got %d authorization answers for %d questions", len(answers), expected)
		}
		return answers, nil
	})
}
