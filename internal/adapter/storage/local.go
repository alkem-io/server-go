package storage

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/alkem-io/server-go/internal/app"
)

// Local is a filesystem directory. A staging directory (OpenStages) also tracks the stages it created and
// has not discarded, so its reaper never removes a live stage.
type Local struct {
	directory string
	live      *liveStages
}

func NewLocal(ctx context.Context, directory string) (*Local, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if directory == "" {
		return nil, errors.New("storage directory is empty")
	}
	directory = filepath.Clean(directory)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return nil, fmt.Errorf("create storage directory: %w", err)
	}
	return &Local{directory: directory}, nil
}

// OpenLocal opens an existing target directory: a missing or replaced root is refused, never created, so an unmounted
// volume cannot pass for an empty target.
func OpenLocal(ctx context.Context, directory string) (*Local, error) {
	if directory == "" {
		return nil, errors.New("storage directory is empty")
	}
	// One cleaned root: Put compares a stage's directory with it, and an uncleaned one would never match (parity-targets B24).
	target := &Local{directory: filepath.Clean(directory)}
	if err := target.Reachable(ctx); err != nil {
		return nil, fmt.Errorf("storage directory: %w", err)
	}
	return target, nil
}

func (s *Local) Stage(ctx context.Context) (app.StagedBlob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(s.directory, stagePrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create blob stage: %w", err)
	}
	stage := &localStage{file: f, digest: app.NewFileHash(), namer: newBlobNamer(), done: ctx.Done(), createdAt: time.Now()}
	if s.live != nil {
		stage.release = s.live.add(filepath.Base(f.Name()))
	}
	return stage, nil
}

func (s *Local) Put(ctx context.Context, name string, stage app.StagedBlob) error {
	if err := ValidateBlobName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// a durable target never creates its own root: a detached mount refuses the put (parity-targets B2)
	if err := s.confirmRoot(ctx); err != nil {
		return err
	}
	local, ok := stage.(*localStage)
	if !ok || local.unlinked || filepath.Dir(local.file.Name()) != s.directory {
		return s.copyStage(ctx, name, stage)
	}
	if local.closed {
		return os.ErrClosed
	}
	if err := os.MkdirAll(filepath.Dir(s.blobPath(name)), 0o750); err != nil {
		return err
	}
	local.sealed = true
	if err := local.file.Sync(); err != nil {
		return fmt.Errorf("sync blob stage: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Link(local.file.Name(), s.blobPath(name)); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("publish blob: %w", err)
		}
		if err := s.verify(ctx, name, stage.Hash(), stage.Size()); err != nil {
			return err
		}
	}
	if err := syncDirectory(ctx, filepath.Dir(s.blobPath(name))); err != nil {
		return err
	}
	// file-service's local adapter drops the stage name right after the link; here right after the durable link, so a retry
	// of an unacknowledged put still has it and a crash before Discard leaves no second name for a purge to miss
	// (parity-targets B14).
	local.unlink()
	return nil
}

func (s *Local) verify(ctx context.Context, name string, expected [32]byte, size int64) error {
	r, err := s.Open(ctx, name)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	if _, err := io.Copy(io.Discard, app.NewVerifiedFileReader(app.ObserveReplicaTransfer(ctx, r), expected, size)); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Local) copyStage(ctx context.Context, name string, source app.StagedBlob) error {
	r, err := source.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	destination, err := s.Stage(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = destination.Discard() }()
	if _, err := io.Copy(destination, app.ObserveReplicaTransfer(ctx, r)); err != nil {
		return fmt.Errorf("copy blob to target: %w", app.StageCancellationCause(ctx, err))
	}
	if source.Hash() != destination.Hash() || source.Size() != destination.Size() {
		return errors.New("blob target hash or size mismatch")
	}
	return s.Put(ctx, name, destination)
}

func (s *Local) Open(ctx context.Context, name string) (app.BlobReader, error) {
	if err := ValidateBlobName(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.blobPath(name))
	if errors.Is(err, os.ErrNotExist) {
		if rootErr := s.confirmRoot(ctx); rootErr != nil {
			return nil, rootErr
		}
	}
	return f, err
}

// confirmRoot is file-replication-service e1f7f37 filesystem Sink.confirmRoot: a root that is gone or replaced is a target
// failure, never an object absence (parity-targets B2).
func (s *Local) confirmRoot(ctx context.Context) error {
	if err := s.Reachable(ctx); err != nil {
		return targetUnavailable{cause: err}
	}
	return nil
}

// targetUnavailable is an object read whose target root is gone: a target failure, never an object absence, although the
// root's own error is ENOENT (as the S3 adapter confirms its bucket on NoSuchKey).
type targetUnavailable struct{ cause error }

func (e targetUnavailable) Error() string { return "storage target unavailable: " + e.cause.Error() }

func (s *Local) Delete(ctx context.Context, name string) error {
	if err := ValidateBlobName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := os.Remove(s.blobPath(name))
	if errors.Is(err, os.ErrNotExist) {
		// a missing blob is success only under a present root; a detached mount is never read as erased (parity-targets B2)
		return s.confirmRoot(ctx)
	}
	if err != nil {
		return err
	}
	return syncDirectory(ctx, filepath.Dir(s.blobPath(name)))
}

// Reachable confirms the target directory is present (readiness).
func (s *Local) Reachable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(s.directory)
	if err == nil && !info.IsDir() {
		err = errors.New("storage target endpoint is not a directory")
	}
	return err
}

// WriteProbe is file-replication-service e1f7f37 filesystem Sink.Preflight (fsutil.ProbeWritable): the target directory
// takes and gives back a probe file, so a read-only volume fails start-up instead of every replica (parity-replication C10).
func (s *Local) WriteProbe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	probe, err := os.CreateTemp(s.directory, preflightPrefix+"-*")
	if err != nil {
		return fmt.Errorf("storage directory %s is not writable: %w", s.directory, err)
	}
	_ = probe.Close()
	return os.Remove(probe.Name())
}

// blobPath is the blob's one path (BlobPath) under this target's directory.
func (s *Local) blobPath(name string) string {
	return filepath.Join(s.directory, filepath.FromSlash(BlobPath(name)))
}

type localStage struct {
	createdAt time.Time
	file      *os.File
	digest    hash.Hash
	namer     hash.Hash
	done      <-chan struct{}
	size      int64
	closed    bool
	sealed    bool
	unlinked  bool
	release   func()
}

// unlink removes the stage's own name once its bytes are published under the blob's name; the open handle stays readable.
func (s *localStage) unlink() {
	if os.Remove(s.file.Name()) == nil {
		s.unlinked = true
	}
}

func (s *localStage) Write(p []byte) (int, error) {
	if s.closed || s.sealed {
		return 0, os.ErrClosed
	}
	select {
	case <-s.done:
		return 0, app.ErrStageCanceled
	default:
	}
	n, err := s.file.Write(p)
	_, _ = s.digest.Write(p[:n])
	_, _ = s.namer.Write(p[:n])
	s.size += int64(n)
	return n, err
}

func (s *localStage) Open(ctx context.Context) (app.BlobReader, error) {
	if s.closed {
		return nil, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.unlinked {
		return handleReader{io.NewSectionReader(s.file, 0, s.size)}, nil
	}
	return os.Open(s.file.Name())
}

// handleReader reads a published stage through its still-open handle; closing it leaves the handle to Discard.
type handleReader struct{ *io.SectionReader }

func (handleReader) Close() error { return nil }

func (s *localStage) Hash() [32]byte {
	var digest [32]byte
	copy(digest[:], s.digest.Sum(nil))
	return digest
}

// Name is the naming function's value for the staged bytes (names.go), never the content hash.
func (s *localStage) Name() string { return blobName(s.namer) }

func (s *localStage) CreatedAt() time.Time { return s.createdAt }

func (s *localStage) Size() int64 { return s.size }

func (s *localStage) Discard() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var removed error
	if !s.unlinked {
		removed = os.Remove(s.file.Name())
	}
	err := errors.Join(s.file.Close(), removed)
	if s.release != nil {
		s.release()
	}
	return err
}

// Reworked from file-replication-service e1f7f37 internal/fsutil.syncDir.
func syncDirectory(ctx context.Context, directory string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	handle, err := os.Open(directory) //nolint:gosec // configured storage directory, never a request path
	if err != nil {
		return err
	}
	if err := handle.Sync(); err != nil {
		_ = handle.Close()
		return err
	}
	return handle.Close()
}
