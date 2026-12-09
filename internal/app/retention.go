package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// RetentionService is the one declared retention sweeper: on each tick it runs the handler registered under each
// declared family, one family's failure not holding the others back. A declared family without a handler is inactive until its owning
// consumer lands, and is named once. Drafts keep their own loop, off retention_policy.
type RetentionService struct {
	Families func(context.Context) ([]string, error) // the declared ones (retention_policy)
	Handlers map[string]func(context.Context) error  // by family
	Actor    uuid.UUID                               // the core service actor, attribution only
	Interval time.Duration
	Logger   *zap.Logger
}

func (s *RetentionService) Run(ctx context.Context) {
	named := map[string]bool{}
	TickLoop(ctx, s.Interval, 0, func(ctx context.Context) error {
		ctx = WithActor(ctx, ActorContext{Requester: s.Actor, Effective: s.Actor})
		families, err := s.Families(ctx)
		for _, family := range families {
			sweep, active := s.Handlers[family]
			if !active {
				if !named[family] {
					s.Logger.Info("declared retention family has no handler yet", zap.String("family", family))
				}
				named[family] = true
				continue
			}
			if sweepErr := sweep(ctx); sweepErr != nil {
				err = errors.Join(err, fmt.Errorf("retention family %s: %w", family, sweepErr))
			}
		}
		return err
	}, func(cause any, panicked bool) {
		s.Logger.Error("retention sweep failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
	})
}
