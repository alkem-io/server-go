package storage_test

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

type stageCancelSignal struct {
	done   <-chan struct{}
	cancel context.CancelCauseFunc
	cause  error
	read   atomic.Bool // set by the copy, which replication may abandon at cancellation and finish concurrently
}

func (s *stageCancelSignal) trigger() {
	s.read.Store(true)
	if s.cancel != nil {
		s.cancel(s.cause)
	} else {
		<-s.done
	}
}

type stageCancelBlob struct {
	app.BlobReader
	signal *stageCancelSignal
}

func (r stageCancelBlob) Read(p []byte) (int, error) {
	r.signal.trigger()
	return r.BlobReader.Read(p)
}

type stageCancelStorage struct {
	app.BlobStorage
	signal *stageCancelSignal
}

func (s stageCancelStorage) Open(ctx context.Context, name string) (app.BlobReader, error) {
	reader, err := s.BlobStorage.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	return stageCancelBlob{BlobReader: reader, signal: s.signal}, nil
}

type stageCancelSource struct {
	app.StagedBlob
	signal *stageCancelSignal
}

func (s stageCancelSource) Open(ctx context.Context) (app.BlobReader, error) {
	reader, err := s.StagedBlob.Open(ctx)
	if err != nil {
		return nil, err
	}
	return stageCancelBlob{BlobReader: reader, signal: s.signal}, nil
}

type stageCancelRepository struct {
	work app.BlobReplication
}

func (r stageCancelRepository) ReplicaCandidates(context.Context, app.ReplicaSelection) ([]app.ReplicaCandidate, error) {
	return []app.ReplicaCandidate{{Hash: r.work.Hash, Target: r.work.Target}}, nil
}

func (r stageCancelRepository) ReplicateBlob(ctx context.Context, _ app.ReplicaCandidate, process func(context.Context, app.BlobReplication) error) (bool, error) {
	return false, process(ctx, r.work)
}

func (stageCancelRepository) RepairReplicaGaps(context.Context) (int64, error) { return 0, nil }

func (stageCancelRepository) ReplicaStates(context.Context) ([]app.ReplicaTargetState, error) {
	return nil, nil
}

func TestStageCancellationPreservesCauseAtCopyBoundaries(t *testing.T) {
	for _, boundary := range []string{"replication", "storage-copy"} {
		for _, deadline := range []bool{false, true} {
			t.Run(boundary+"/"+map[bool]string{false: "custom-cause", true: "deadline"}[deadline], func(t *testing.T) {
				setup := context.Background()
				primary, err := storage.NewLocal(setup, t.TempDir())
				require.NoError(t, err)
				directory := t.TempDir()
				target, err := storage.NewLocal(setup, directory)
				require.NoError(t, err)
				data := "staging cause boundary"
				blob := storage.BlobForTest(data)
				source, err := primary.Stage(setup)
				require.NoError(t, err)
				defer func() { require.NoError(t, source.Discard()) }()
				_, err = io.WriteString(source, data)
				require.NoError(t, err)
				require.NoError(t, primary.Put(setup, blob.Name, source))
				ctx, cancel := context.WithCancelCause(setup)
				defer cancel(nil)
				want := errors.New("source retired during copy")
				signal := &stageCancelSignal{cancel: cancel, cause: want}
				if deadline {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(setup, time.Second)
					defer stop()
					want = context.DeadlineExceeded
					signal = &stageCancelSignal{done: ctx.Done()}
				}
				actor := uuid.New()
				ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
				repo := stageCancelRepository{work: app.BlobReplication{Blob: blob, Target: "replica", Sources: []string{"primary"}}}
				switch boundary {
				case "replication":
					targets := map[string]app.BlobStorage{"primary": stageCancelStorage{BlobStorage: primary, signal: signal}, "replica": target}
					service := app.FileReplicationService{Repository: repo, Staging: target, Targets: targets, Logger: zap.NewNop()}
					_, err = service.Replicate(ctx, 1)
				case "storage-copy":
					err = target.Put(ctx, blob.Name, stageCancelSource{StagedBlob: source, signal: signal})
				}
				require.True(t, signal.read.Load(), "cancellation must occur while copying bytes into a stage")
				require.ErrorIs(t, err, want)
				require.NotErrorIs(t, err, app.ErrStageCanceled, "the context-bearing boundary resolves the signal")
				// the replication worker is freed at cancellation and the abandoned copy discards its stage as it returns
				// (parity-replication B4), so the directory empties right after
				require.Eventually(t, func() bool {
					entries, err := os.ReadDir(directory)
					return err == nil && len(entries) == 0
				}, time.Second, time.Millisecond, "cancelled copies discard stages and publish no bytes")
			})
		}
	}
}
