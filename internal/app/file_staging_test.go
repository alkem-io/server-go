package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
)

// neverAttached is the removal's repository in memory: pages of candidates after a cursor, and a removal outcome per file.
type neverAttached struct {
	files   []app.NeverAttachedFile
	refuse  map[uuid.UUID]error
	pageErr error
	removed []uuid.UUID
	cancel  func()
}

func (n *neverAttached) NeverAttachedFiles(_ context.Context, after *app.NeverAttachedFile) ([]app.NeverAttachedFile, error) {
	if n.pageErr != nil && after != nil {
		return nil, n.pageErr
	}
	start := 0
	if after != nil {
		for i, file := range n.files {
			if file.ID == after.ID {
				start = i + 1
			}
		}
	}
	return n.files[start:min(start+2, len(n.files))], nil
}

func (n *neverAttached) RemoveNeverAttachedFile(_ context.Context, file app.NeverAttachedFile) (bool, error) {
	if n.cancel != nil {
		n.cancel()
	}
	if err := n.refuse[file.ID]; err != nil {
		return false, err
	}
	n.removed = append(n.removed, file.ID)
	n.refuse[file.ID] = errors.New("already removed")
	return true, nil
}

func (n *neverAttached) RemoveAbortedBlobs(context.Context) error { return nil }

func candidates(count int) []app.NeverAttachedFile {
	files := make([]app.NeverAttachedFile, count)
	for i := range files {
		files[i] = app.NeverAttachedFile{ID: uuid.New()}
	}
	return files
}

// TestNeverAttachedRemovalPagesEveryCandidateOnce: every page is walked after its last candidate, a refused removal is reported
// with the others still removed, a failing page ends the pass with what failed so far, and cancellation stops it.
func TestNeverAttachedRemovalPagesEveryCandidateOnce(t *testing.T) {
	files := candidates(5)
	repository := &neverAttached{files: files, refuse: map[uuid.UUID]error{files[1].ID: errors.New("still referenced")}}
	removed, err := (&app.NeverAttachedFileService{Repository: repository}).Reconcile(t.Context())
	require.Equal(t, 4, removed)
	require.ErrorContains(t, err, "remove never-attached file "+files[1].ID.String()+": still referenced")
	require.Equal(t, []uuid.UUID{files[0].ID, files[2].ID, files[3].ID, files[4].ID}, repository.removed)

	failing := &neverAttached{files: candidates(3), refuse: map[uuid.UUID]error{}, pageErr: errors.New("ledger down")}
	removed, err = (&app.NeverAttachedFileService{Repository: failing}).Reconcile(t.Context())
	require.Equal(t, 2, removed)
	require.ErrorContains(t, err, "ledger down")

	ctx, cancel := context.WithCancel(t.Context())
	stopping := &neverAttached{files: candidates(3), refuse: map[uuid.UUID]error{}, cancel: cancel}
	removed, err = (&app.NeverAttachedFileService{Repository: stopping}).Reconcile(ctx)
	require.Equal(t, 1, removed)
	require.ErrorIs(t, err, context.Canceled)
}

// TestNeverAttachedRemovalRunsOnItsCadence: Run passes at once and then on the interval, logging what it removed and what failed.
func TestNeverAttachedRemovalRunsOnItsCadence(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	files := candidates(1)
	repository := &neverAttached{files: files, refuse: map[uuid.UUID]error{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	service := &app.NeverAttachedFileService{Repository: repository, Interval: time.Millisecond, Logger: zap.New(core)}
	go func() { service.Run(ctx); close(done) }()
	require.Eventually(t, func() bool { return logs.FilterMessage("never-attached upload removal failed").Len() > 0 }, time.Second, time.Millisecond)
	cancel()
	<-done
	require.Equal(t, 1, logs.FilterMessage("never-attached uploads removed").Len(), "the first pass removes the one candidate")
}
