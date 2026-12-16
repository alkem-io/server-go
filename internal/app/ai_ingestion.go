package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// refreshContributorKnowledge admits a knowledge refresh for a caller who may update the contributor:
// the caller must also read the source the contributor answers from.
func refreshContributorKnowledge(ctx context.Context, tx CreationTx, agent uuid.UUID) error {
	p, err := tx.ReadAgentPersona(ctx, agent)
	if err != nil {
		return err
	}
	if sourceID := p.EffectiveKnowledge(); sourceID != nil {
		if err := contributorKnowledge(ctx, tx, agent, *sourceID); err != nil {
			return err
		}
	}
	// No engine takes a refresh command yet, so an admitted request is refused here and nothing is queued.
	return &ValidationError{Message: "This contributor engine does not support knowledge refresh.", Cause: domain.ErrInvalid}
}
