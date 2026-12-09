package app_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type switchableVerdicts struct {
	mu       sync.Mutex
	readable map[uuid.UUID]bool
	err      error
	calls    int
}

func (s *switchableVerdicts) FileOccurrenceAccess(_ context.Context, actor, _ uuid.UUID, occurrence app.FileAccessRequest) (app.FileOccurrenceVerdict, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	matches := int64(0)
	if occurrence.Owner != nil && *occurrence.Slot == "attachment" {
		matches = 1
	}
	return app.FileOccurrenceVerdict{Readable: s.readable[actor], OwnerReadable: s.readable[actor], Matches: matches}, s.err
}

func (s *switchableVerdicts) set(actor uuid.UUID, readable bool, err error) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readable[actor], s.err = readable, err
	return s.calls
}

// TestFileVerdictCacheBoundsRevocationAndNeverCrossesKeys: core keeps a definitive verdict per actor, file and occurrence
// for the TTL only (the bound for a revoked reader); another actor or occurrence asks the evaluator, and an
// error is never kept.
func TestFileVerdictCacheBoundsRevocationAndNeverCrossesKeys(t *testing.T) {
	ctx := t.Context()
	reader, stranger, file, owner := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	attachment, avatar := "attachment", "avatar"
	repository := &switchableVerdicts{readable: map[uuid.UUID]bool{reader: true}}
	service := &app.FileAccessService{Repository: repository, TTL: 300 * time.Millisecond}
	check := func(actor uuid.UUID, occurrence app.FileAccessRequest) bool {
		t.Helper()
		result, err := service.Check(ctx, actor, file, occurrence)
		require.NoError(t, err)
		return result.Allowed
	}

	require.True(t, check(reader, app.FileAccessRequest{}))
	revokedAt := time.Now()
	calls := repository.set(reader, false, nil)
	require.True(t, check(reader, app.FileAccessRequest{}), "a revoked reader keeps the cached verdict inside the TTL")
	require.Equal(t, calls, repository.set(reader, false, nil), "the hit asked no evaluator")
	require.False(t, check(stranger, app.FileAccessRequest{}), "another actor never reads the reader's verdict")
	require.False(t, check(reader, app.FileAccessRequest{Owner: &owner, Slot: &attachment}), "another occurrence asks afresh")
	require.Eventually(t, func() bool { return !check(reader, app.FileAccessRequest{}) }, 2*time.Second, 20*time.Millisecond)
	require.Less(t, time.Since(revokedAt), service.TTL+time.Second, "the revoked reader is refused once the TTL passes")

	repository.set(reader, true, nil)
	require.False(t, check(reader, app.FileAccessRequest{Owner: &owner, Slot: &avatar}), "no matching occurrence is a definitive refusal")
	failure := errors.New("evaluator unavailable")
	failed := uuid.New()
	repository.set(stranger, true, failure)
	_, err := service.Check(ctx, stranger, failed, app.FileAccessRequest{})
	require.ErrorIs(t, err, failure)
	calls = repository.set(stranger, true, nil)
	for range 2 {
		result, err := service.Check(ctx, stranger, failed, app.FileAccessRequest{})
		require.NoError(t, err)
		require.True(t, result.Allowed)
	}
	require.Equal(t, calls+1, repository.set(stranger, true, nil), "the failed check was not kept: the next one asks once, then it is kept")

	uncached := &app.FileAccessService{Repository: repository}
	calls = repository.set(reader, true, nil)
	for range 3 {
		_, err = uncached.Check(ctx, reader, file, app.FileAccessRequest{})
		require.NoError(t, err)
	}
	require.Equal(t, calls+3, repository.set(reader, true, nil), "without a TTL every check asks the evaluator")
}

type orderedVerdicts struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	slow    time.Duration
}

func (o *orderedVerdicts) FileOccurrenceAccess(context.Context, uuid.UUID, uuid.UUID, app.FileAccessRequest) (app.FileOccurrenceVerdict, error) {
	o.mu.Lock()
	o.calls++
	first := o.calls == 1
	o.mu.Unlock()
	if first && o.release != nil {
		close(o.entered)
		<-o.release
		return app.FileOccurrenceVerdict{Readable: true}, nil
	}
	time.Sleep(o.slow)
	return app.FileOccurrenceVerdict{Readable: o.slow > 0}, nil
}

// TestFileVerdictCacheKeepsTheNewestEvaluation: an allow read before a revocation and finished after a deny read never
// replaces that deny, and a verdict lives only until TTL after its own evaluation started (the revocation bound).
func TestFileVerdictCacheKeepsTheNewestEvaluation(t *testing.T) {
	ctx := t.Context()
	reader, file := uuid.New(), uuid.New()
	repository := &orderedVerdicts{entered: make(chan struct{}), release: make(chan struct{})}
	service := &app.FileAccessService{Repository: repository, TTL: time.Minute}
	older := make(chan bool, 1)
	go func() {
		result, err := service.Check(ctx, reader, file, app.FileAccessRequest{})
		if err != nil {
			older <- false
			return
		}
		older <- result.Allowed
	}()
	<-repository.entered
	newer, err := service.Check(ctx, reader, file, app.FileAccessRequest{})
	require.NoError(t, err)
	require.False(t, newer.Allowed, "the read that started after the revocation denies")
	close(repository.release)
	require.True(t, <-older, "the older read answers its own caller")
	after, err := service.Check(ctx, reader, file, app.FileAccessRequest{})
	require.NoError(t, err)
	require.False(t, after.Allowed, "the older allow never replaces the newer deny")
	require.Equal(t, 2, repository.calls, "the newer deny is kept")

	slow := &orderedVerdicts{slow: 150 * time.Millisecond}
	bounded := &app.FileAccessService{Repository: slow, TTL: 100 * time.Millisecond}
	for range 2 {
		result, err := bounded.Check(ctx, reader, file, app.FileAccessRequest{})
		require.NoError(t, err)
		require.True(t, result.Allowed)
	}
	require.Equal(t, 2, slow.calls, "a verdict whose evaluation outlived the TTL is never kept")
}
