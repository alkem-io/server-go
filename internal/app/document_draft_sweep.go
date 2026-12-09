package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

var ErrDraftNotExpired = errors.New("document is no longer an expired draft")

// DraftSweepService is the draft retention sweep: a draft whose expiry has passed
// and that was not updated for a whole documents/draft_ttl since (the grace) is removed by deleteDocument's tombstone
// transition, each in its own transaction whose DELETE carries the expiry and idle predicates, as the core service
// actor; a live draft stays.
// DRAFT_EXPIRED is the client's reading of the NOT_FOUND that follows.
type DraftSweepService struct {
	Tx       Transactor
	Actor    uuid.UUID
	Interval time.Duration
	Logger   *zap.Logger
}

func (s *DraftSweepService) Run(ctx context.Context) {
	TickLoop(ctx, s.Interval, 0, func(ctx context.Context) error {
		removed, err := s.Sweep(ctx)
		if removed > 0 {
			s.Logger.Info("expired drafts removed", zap.Int("documents", removed))
		}
		return err
	}, func(cause any, panicked bool) {
		s.Logger.Error("retention sweep failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
	})
}

// Sweep removes one page of expired drafts and answers how many removals committed.
func (s *DraftSweepService) Sweep(ctx context.Context) (int, error) {
	ctx = WithActor(ctx, ActorContext{Requester: s.Actor, Effective: s.Actor})
	var expired []uuid.UUID
	if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		var err error
		expired, err = tx.Documents().ExpiredDrafts(ctx)
		return err
	}); err != nil {
		return 0, fmt.Errorf("expired drafts: %w", err)
	}
	removed := 0
	for _, id := range expired {
		done, err := s.Remove(ctx, id)
		if err != nil {
			return removed, err
		}
		if done {
			removed++
		}
	}
	return removed, nil
}

// Remove removes one draft in its own transaction when it is still eligible as the destructive statement runs (the
// statement-time predicate); a renewal committed since the listing keeps it. It answers whether the removal committed.
func (s *DraftSweepService) Remove(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx = WithActor(ctx, ActorContext{Requester: s.Actor, Effective: s.Actor})
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		_, err := deleteDocumentWithFact(ctx, tx, id, SweepDraft)
		return err
	})
	switch {
	case errors.Is(err, ErrDraftNotExpired):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("remove expired draft %s: %w", id, err)
	default:
		return true, nil
	}
}
