package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// NeverAttachedFile is a committed upload the 24-hour removal may take: its row, the blob it names and its bucket.
type NeverAttachedFile struct {
	ID     uuid.UUID
	Hash   [32]byte
	Bucket uuid.UUID
}

type NeverAttachedFileRepository interface {
	NeverAttachedFiles(context.Context, *NeverAttachedFile) ([]NeverAttachedFile, error)
	RemoveNeverAttachedFile(context.Context, NeverAttachedFile) (bool, error)
	RemoveAbortedBlobs(context.Context) error
}

// NeverAttachedFileService is core's 24-hour removal of uploads that never became content:
// it removes old files that were never attached and the rows of uploads that never committed, and retains blob bytes.
type NeverAttachedFileService struct {
	Repository NeverAttachedFileRepository
	Interval   time.Duration
	Logger     *zap.Logger
}

// Run is the removal on the file reconciliation cadence, an immediate pass first, until ctx ends.
func (s *NeverAttachedFileService) Run(ctx context.Context) {
	TickLoop(ctx, s.Interval, 0, func(ctx context.Context) error {
		removed, err := s.Reconcile(ctx)
		if removed > 0 {
			s.Logger.Info("never-attached uploads removed", zap.Int("files", removed))
		}
		return err
	}, func(cause any, panicked bool) {
		s.Logger.Error("never-attached upload removal failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
	})
}

func (s *NeverAttachedFileService) Reconcile(ctx context.Context) (int, error) {
	removed, err := sweepPages(ctx, s.Repository.NeverAttachedFiles, func(ctx context.Context, file NeverAttachedFile) (bool, error) {
		removed, err := s.Repository.RemoveNeverAttachedFile(ctx, file)
		if err != nil {
			return false, fmt.Errorf("remove never-attached file %s: %w", file.ID, err)
		}
		return removed, nil
	})
	if err == nil {
		err = s.Repository.RemoveAbortedBlobs(ctx)
	}
	return removed, err
}
