package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const stagePrefix = ".stage-"

type liveStages struct {
	mu    sync.Mutex
	names map[string]struct{}
}

func (l *liveStages) add(name string) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.names[name] = struct{}{}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.names, name)
	}
}

func (l *liveStages) has(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.names[name]
	return ok
}

// StageReaper removes the stages a crashed process left in this container's staging directory once they are older than the
// platform's staging retention: one container owns its volume, as legacy, and the
// live-stage record keeps every stage this process may still write, so age alone never decides.
type StageReaper struct {
	staging *Local
}

// OpenStages opens the local staging directory; every stage created through the returned Local is known live until discarded.
func OpenStages(ctx context.Context, directory string) (*Local, *StageReaper, error) {
	staging, err := NewLocal(ctx, directory)
	if err != nil {
		return nil, nil, err
	}
	staging.live = &liveStages{names: map[string]struct{}{}}
	return staging, &StageReaper{staging: staging}, nil
}

// Reap removes every stage in the directory that this process did not create or has discarded and that is older than
// retention; it returns how many it removed.
func (r *StageReaper) Reap(ctx context.Context, retention time.Duration) (int, error) {
	entries, err := os.ReadDir(r.staging.directory)
	if err != nil {
		return 0, fmt.Errorf("list stages: %w", err)
	}
	cutoff := time.Now().Add(-retention)
	removed := 0
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, stagePrefix) || entry.IsDir() || r.staging.live.has(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
			continue
		}
		if err := os.Remove(filepath.Join(r.staging.directory, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(failures...)
}
