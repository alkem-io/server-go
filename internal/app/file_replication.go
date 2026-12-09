package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// The replication engine merges file-backup-service's runtime into the canonical ledger: the values
// below are legacy's defaults (cmd/file/replication internal/config/config.go:356-367), except the terminal count, which is
// a single counter.
const (
	ReplicaTerminalAttempts = 8
	replicaWorkers          = 8
	replicaCircuitFailures  = 5
	replicaCircuitCooldown  = time.Minute
	replicaTargetStall      = time.Minute
)

// BlobObjectTimeout is file-replication-service e1f7f37 DefaultPerObjectTimeout (domain/backfill.go:169): one object's copy or
// fetch is bounded by it, never by an invented shorter ceiling.
const BlobObjectTimeout = 30 * time.Minute

// ErrReplicaSource marks a replication whose every source failed to be read and verified: the target is not at fault, so its
// circuit records nothing and the loss is reported apart from a target failure.
var ErrReplicaSource = errors.New("no source replica could be read and verified")

var ErrReplicaTargetStalled = errors.New("replica target stalled")

// FileReplicationService fills a target from any present replica of the blob: there is no primary, sources on targets whose
// circuit is closed are tried first, and a source whose fetch or verification fails falls through to the next.
type FileReplicationService struct {
	Repository FileReplicationRepository
	Staging    BlobStorage
	Targets    map[string]BlobStorage
	// TargetStall bounds the wait for progress on a single destination, independently of its siblings.
	TargetStall time.Duration
	// Circuit opens a target after repeated put failures: an open target starts no put and uses no attempt.
	// Nil runs without one.
	Circuit *CircuitBreaker
	Logger  *zap.Logger
	Observe func(BlobReplication, error)
}

func NewFileReplicationService(repository FileReplicationRepository, staging BlobStorage, targets map[string]BlobStorage, logger *zap.Logger) *FileReplicationService {
	return &FileReplicationService{Repository: repository, Staging: staging, Targets: targets,
		TargetStall: replicaTargetStall, Circuit: NewCircuitBreaker(replicaCircuitFailures, replicaCircuitCooldown), Logger: logger}
}

// Replicate runs one pass: it adds the rows a later-added target lacks, reports lag and terminal rows from the ledger, and
// copies up to batch due replicas with a bounded worker pool; one row's failure never stops its siblings. It returns how
// many replicas it made present.
func (s *FileReplicationService) Replicate(ctx context.Context, batch int32) (int, error) {
	var failures []error
	if repaired, err := s.Repository.RepairReplicaGaps(ctx); err != nil {
		failures = append(failures, fmt.Errorf("repair replica gaps: %w", err))
	} else if repaired > 0 {
		s.Logger.Info("replica rows added for targets that lacked them", zap.Int64("rows", repaired))
	}
	if err := s.report(ctx); err != nil {
		failures = append(failures, err)
	}
	candidates, err := s.Repository.ReplicaCandidates(ctx, s.Circuit.selection(batch))
	if err != nil {
		return 0, errors.Join(append(failures, err)...)
	}
	byHash := make(map[[32]byte][]ReplicaCandidate)
	hashes := make([][32]byte, 0, len(candidates))
	for _, candidate := range candidates {
		if _, exists := byHash[candidate.Hash]; !exists {
			hashes = append(hashes, candidate.Hash)
		}
		byHash[candidate.Hash] = append(byHash[candidate.Hash], candidate)
	}
	var copied atomic.Int64
	var mu sync.Mutex
	work := make(chan []ReplicaCandidate)
	var workers sync.WaitGroup
	for range min(replicaWorkers, len(hashes)) {
		workers.Add(1)
		go func(ctx context.Context) {
			defer workers.Done()
			for candidates := range work {
				present, err := s.fanOut(ctx, candidates)
				copied.Add(int64(present))
				if err != nil {
					mu.Lock()
					failures = append(failures, err)
					mu.Unlock()
				}
			}
		}(ctx)
	}
feed:
	for _, hash := range hashes {
		select {
		case work <- byHash[hash]:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	workers.Wait()
	return int(copied.Load()), errors.Join(failures...)
}

// fanOut stages the source once, then lets every due destination advance its own ledger independently.
func (s *FileReplicationService) fanOut(ctx context.Context, candidates []ReplicaCandidate) (int, error) {
	deadline := time.Now().Add(BlobObjectTimeout)
	leader, ready := make(chan struct{}, 1), make(chan struct{})
	var source replicaStage
	var workers, puts sync.WaitGroup
	present, failures := make([]bool, len(candidates)), make([]error, len(candidates))
	for i, candidate := range candidates {
		if s.Circuit != nil && s.Circuit.Open(candidate.Target) {
			continue
		}
		workers.Add(1)
		go func(ctx context.Context) {
			defer workers.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					failures[i] = fmt.Errorf("blob replica worker panicked for target %s: %v", candidate.Target, recovered)
				}
			}()
			present[i], failures[i] = s.Repository.ReplicateBlob(ctx, candidate, func(ctx context.Context, work BlobReplication) error {
				object, cancel := context.WithDeadline(ctx, deadline)
				defer cancel()
				return s.copyToReplica(object, work, leader, ready, &source, &puts)
			})
		}(ctx)
	}
	workers.Wait()
	if source.blob != nil {
		// An abandoned OS call may still own a reader of the stage. Leave disposal to the last actual put.
		go func() {
			puts.Wait()
			_ = source.blob.Discard()
		}()
	}
	count := 0
	for _, copied := range present {
		if copied {
			count++
		}
	}
	return count, errors.Join(failures...)
}

type replicaStage struct {
	blob StagedBlob
	err  error
}

func (s *FileReplicationService) copyToReplica(ctx context.Context, work BlobReplication, leader chan struct{}, ready chan struct{},
	source *replicaStage, puts *sync.WaitGroup,
) error {
	target, ok := s.Targets[work.Target]
	if !ok {
		return s.replicaResult(work, fmt.Errorf("storage target %s is unavailable", work.Target))
	}
	select {
	case leader <- struct{}{}:
		*source = s.stageReplica(ctx, work)
		close(ready)
	default:
		select {
		case <-ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if source.err != nil {
		return s.replicaResult(work, source.err)
	}
	return s.replicaResult(work, s.putReplica(ctx, work, target, source.blob, puts))
}

func (s *FileReplicationService) replicaResult(work BlobReplication, err error) error {
	if errors.Is(err, ErrReplicaNotDue) || errors.Is(err, context.Canceled) {
		return err
	}
	s.record(work.Target, err)
	if s.Observe != nil {
		s.Observe(work, err)
	}
	if err != nil {
		message := "blob replica copy failed"
		if errors.Is(err, ErrReplicaSource) {
			message = "blob replica source lost"
		}
		s.Logger.Warn(message, zap.String("target", work.Target), zap.Binary("content_hash", work.Hash[:]),
			zap.Int32("attempt", work.Attempt), zap.Error(err))
	}
	return err
}

// record feeds the target's circuit with the outcome of a put it started; a lost source is not the target's failure.
func (s *FileReplicationService) record(target string, err error) {
	if s.Circuit == nil || errors.Is(err, ErrReplicaSource) {
		return
	}
	s.Circuit.Record(target, err == nil)
}

// report is the ledger's monitoring: lag per target, and the rows that reached the
// terminal attempt count, a worker killed on its eighth included.
func (s *FileReplicationService) report(ctx context.Context) error {
	states, err := s.Repository.ReplicaStates(ctx)
	if err != nil {
		return fmt.Errorf("replica states: %w", err)
	}
	for _, state := range states {
		if state.Terminal > 0 {
			s.Logger.Error("blob replicas exhausted their attempts", zap.String("target", state.Target), zap.Int64("replicas", state.Terminal))
		}
		if state.Pending > 0 {
			s.Logger.Info("replication lag", zap.String("target", state.Target), zap.Int64("pending", state.Pending),
				zap.Duration("oldest", state.Oldest))
		}
	}
	return nil
}

// stageReplica falls back to another present copy if a source fails verification.
func (s *FileReplicationService) stageReplica(ctx context.Context, work BlobReplication) replicaStage {
	reply := make(chan replicaStage)
	go func(ctx context.Context) {
		result := s.verifiedStage(ctx, work)
		select {
		case reply <- result:
		case <-ctx.Done():
			if result.blob != nil {
				_ = result.blob.Discard()
			}
		}
	}(ctx)
	select {
	case result := <-reply:
		return result
	case <-ctx.Done():
		return replicaStage{err: fmt.Errorf("%w: %w", ErrReplicaSource, context.Cause(ctx))}
	}
}

func (s *FileReplicationService) verifiedStage(ctx context.Context, work BlobReplication) (result replicaStage) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result.err = fmt.Errorf("%w: replica source panicked: %v", ErrReplicaSource, recovered)
		}
	}()
	names := slices.Clone(work.Sources)
	if s.Circuit != nil {
		slices.SortStableFunc(names, func(a, b string) int {
			switch down := s.Circuit.Down(a); {
			case down == s.Circuit.Down(b):
				return 0
			case down:
				return 1
			default:
				return -1
			}
		})
	}
	sources := BlobStorages(names, s.Targets)
	if len(sources) == 0 {
		return replicaStage{err: fmt.Errorf("%w: no present replica on a reachable storage target", ErrReplicaSource)}
	}
	var failures []error
	for _, source := range sources {
		staged, err := s.readReplica(ctx, source, work.Blob)
		if err == nil {
			return replicaStage{blob: staged}
		}
		failures = append(failures, err)
		if ctx.Err() != nil {
			break
		}
	}
	return replicaStage{err: fmt.Errorf("%w: %w", ErrReplicaSource, errors.Join(failures...))}
}

func (s *FileReplicationService) readReplica(ctx context.Context, source BlobStorage, blob Blob) (_ StagedBlob, err error) {
	reader, err := source.Open(ctx, blob.Name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	stage, err := s.Staging.Stage(ctx)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = stage.Discard()
		}
	}()
	if _, err := io.Copy(stage, NewVerifiedFileReader(reader, blob.Hash, blob.Size)); err != nil {
		return nil, StageCancellationCause(ctx, err)
	}
	if stage.Hash() != blob.Hash || stage.Size() != blob.Size {
		return nil, errors.New("replica source hash or size mismatch")
	}
	keep = true
	return stage, nil
}

func (s *FileReplicationService) putReplica(ctx context.Context, work BlobReplication, target BlobStorage, stage StagedBlob, puts *sync.WaitGroup) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := s.TargetStall
	if stall <= 0 {
		stall = replicaTargetStall
	}
	timer := time.AfterFunc(stall, func() { cancel(ErrReplicaTargetStalled) })
	defer timer.Stop()
	done := ctx.Done()
	ctx = context.WithValue(ctx, replicaProgressKey{}, func() {
		select {
		case <-done:
		default:
			timer.Reset(stall)
		}
	})
	puts.Add(1)
	return RunAbandonable(ctx, func(ctx context.Context) error {
		defer puts.Done()
		if work.StartPut != nil {
			if err := work.StartPut(ctx); err != nil {
				return err
			}
		}
		return target.Put(ctx, work.Name, stage)
	}, context.Cause, func(recovered any) error { return fmt.Errorf("blob replica put panicked: %v", recovered) })
}
