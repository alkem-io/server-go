package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *credentialRepo) Decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []string) ([]bool, error) {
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

func (r *credentialRepo) HasPrivilege(ctx context.Context, actorID, targetID uuid.UUID, privilege string) (bool, error) {
	allowed, err := r.Decide(ctx, actorID, []uuid.UUID{targetID}, []string{privilege})
	if err != nil {
		return false, err
	}
	return allowed[0], nil
}
