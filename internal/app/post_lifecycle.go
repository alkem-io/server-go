package app

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (s *PostService) SetStatus(ctx context.Context, id uuid.UUID, event string, notify *bool) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := postWriteState(ctx, tx, id, "UPDATE")
		if err != nil {
			return err
		}
		if state.Authoring {
			return domain.ErrInvalid
		}
		transition, err := tx.Posts().StatusTransition(ctx, state.Status, event)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrInvalid
		}
		if err != nil {
			return err
		}
		if !postTransitionAllowed(state.Privileges, transition) {
			return domain.ErrForbidden
		}
		if state.Status == transition.To {
			return nil
		}
		changed, err := tx.Posts().ApplyStatus(ctx, id, VerdictActor(ctx), transition.To)
		if err != nil || !changed {
			return err
		}
		if err := tx.Stages().Touch(ctx, id); err != nil {
			return err
		}
		if transition.To != "published" {
			return nil
		}
		fact, err := PostSubjectFact("post.published.v1", VerdictActor(ctx), id, state.Parent, state.RootSpace, state.Kind, state.BoardFraming, "", state.OccurredAt, notify != nil && *notify)
		if err != nil {
			return err
		}
		return tx.Enqueue(ctx, []kind.OutboxEvent{fact})
	})
}

func postTransitionAllowed(privileges []string, transition PostTransition) bool {
	switch transition.Control {
	case "read":
		return transition.Privilege == "" && slices.Contains(privileges, "READ")
	case "privilege":
		return transition.Privilege != "" && slices.Contains(privileges, transition.Privilege)
	default:
		return false
	}
}
