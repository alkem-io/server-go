package app

import "context"

// NativeSyncService provides room history and current state inside one read snapshot.
type NativeSyncService struct {
	Snapshots SyncSnapshots
}

type reading struct {
	SyncReaders
}

// inSnapshot runs a room read using only its request-scoped repositories.
func inSnapshot[T any](ctx context.Context, s *NativeSyncService, read func(context.Context, *reading) (T, error)) (T, error) {
	var out T
	err := s.Snapshots.Snapshot(ctx, func(ctx context.Context, r SyncReaders) error {
		var err error
		out, err = read(ctx, &reading{r})
		return err
	})
	return out, err
}
