package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrFileOccurrenceAmbiguous = errors.New("ambiguous file occurrence")

type FileOccurrenceVerdict struct {
	Readable, OwnerReadable bool
	Matches                 int64
}
type FileAccessRepository interface {
	FileOccurrenceAccess(context.Context, uuid.UUID, uuid.UUID, FileAccessRequest) (FileOccurrenceVerdict, error)
}

// FileVerdictTTL bounds how long core reuses a file verdict, the bound for a revoked reader.
const FileVerdictTTL = 10 * time.Second

// FileAccessService answers the file container's verdict. With a positive TTL it keeps, in core only, each definitive
// verdict per actor, file and occurrence until TTL after the evaluation that produced it started; errors are never kept,
// a hit never crosses actor or occurrence, and an evaluation never replaces the verdict of one that started after it.
type FileAccessService struct {
	Repository FileAccessRepository
	TTL        time.Duration

	mu       sync.Mutex
	verdicts map[fileVerdictKey]fileVerdict
	started  uint64
	swept    time.Time
}

type fileVerdictKey struct {
	actor, file, owner uuid.UUID
	slot               string
	selected           bool
}

type fileVerdict struct {
	allowed bool
	expires time.Time
	order   uint64
}

// evaluation is one verdict read in flight: its start order and time bound what it may store.
type evaluation struct {
	order   uint64
	started time.Time
}

func (s *FileAccessService) Check(ctx context.Context, actor, file uuid.UUID, occurrence FileAccessRequest) (FileAccessResult, error) {
	if file == uuid.Nil || (occurrence.Owner == nil) != (occurrence.Slot == nil) {
		return FileAccessResult{}, fmt.Errorf("file occurrence requires owner and slot together: %w", domain.ErrInvalid)
	}
	if occurrence.Owner != nil && (*occurrence.Owner == uuid.Nil || *occurrence.Slot == "") {
		return FileAccessResult{}, fmt.Errorf("empty file occurrence selector: %w", domain.ErrInvalid)
	}
	key := fileVerdictKey{actor: actor, file: file}
	if occurrence.Owner != nil {
		key.owner, key.slot, key.selected = *occurrence.Owner, *occurrence.Slot, true
	}
	allowed, hit, started := s.lookup(key)
	if hit {
		return FileAccessResult{Allowed: allowed}, nil
	}
	result, err := s.check(ctx, actor, file, occurrence)
	if err == nil {
		s.keep(key, result.Allowed, started)
	}
	return result, err
}

// lookup answers a live cached verdict, or starts an evaluation in order.
func (s *FileAccessService) lookup(key fileVerdictKey) (bool, bool, evaluation) {
	if s.TTL <= 0 {
		return false, false, evaluation{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if verdict, ok := s.verdicts[key]; ok && now.Before(verdict.expires) {
		return verdict.allowed, true, evaluation{}
	}
	s.started++
	return false, false, evaluation{order: s.started, started: now}
}

func (s *FileAccessService) keep(key fileVerdictKey, allowed bool, started evaluation) {
	if s.TTL <= 0 {
		return
	}
	expires := started.started.Add(s.TTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.verdicts == nil {
		s.verdicts = make(map[fileVerdictKey]fileVerdict)
	}
	if now.Sub(s.swept) >= s.TTL {
		for k, v := range s.verdicts {
			if !now.Before(v.expires) {
				delete(s.verdicts, k)
			}
		}
		s.swept = now
	}
	if current, ok := s.verdicts[key]; (ok && current.order > started.order) || !now.Before(expires) {
		return
	}
	s.verdicts[key] = fileVerdict{allowed: allowed, expires: expires, order: started.order}
}

func (s *FileAccessService) check(ctx context.Context, actor, file uuid.UUID, occurrence FileAccessRequest) (FileAccessResult, error) {
	verdict, err := s.Repository.FileOccurrenceAccess(ctx, actor, file, occurrence)
	if err != nil {
		return FileAccessResult{}, err
	}
	if occurrence.Owner == nil {
		return FileAccessResult{Allowed: verdict.Readable}, nil
	}
	if !verdict.OwnerReadable || !verdict.Readable {
		return FileAccessResult{}, nil
	}
	if verdict.Matches > 1 {
		return FileAccessResult{}, ErrFileOccurrenceAmbiguous
	}
	return FileAccessResult{Allowed: verdict.Matches == 1}, nil
}
