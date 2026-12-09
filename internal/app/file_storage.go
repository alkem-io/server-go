package app

import (
	"context"
	"errors"
	"io"
	"time"
)

var ErrStageCanceled = errors.New("staging write canceled")

// ErrBlobMissing means every storage source that was read answered that the object is absent; any other source failure,
// or no present replica to read, is a storage failure, never this error.
var ErrBlobMissing = errors.New("blob absent from every storage target")

// ErrReplicaNotDue means a replica row stopped being due between its start and its put because another worker confirmed it or
// it reached the attempt cap. The put does not begin and nothing is recorded.
var ErrReplicaNotDue = errors.New("replica no longer due")

func StageCancellationCause(ctx context.Context, err error) error {
	if errors.Is(err, ErrStageCanceled) {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
	}
	return err
}

type BlobReader interface {
	io.ReadSeekCloser
	io.ReaderAt
}

type StagedBlob interface {
	CreatedAt() time.Time
	io.Writer
	Open(context.Context) (BlobReader, error)
	Hash() [32]byte
	Name() string
	Size() int64
	Discard() error
}

type replicaProgressKey struct{}

// ObserveReplicaTransfer reports destination progress during both a put and verification of a put that already committed.
func ObserveReplicaTransfer(ctx context.Context, reader io.Reader) io.Reader {
	if progress, ok := ctx.Value(replicaProgressKey{}).(func()); ok {
		return replicaProgressReader{Reader: reader, progress: progress}
	}
	return reader
}

// ObserveReplicaStream observes a network body below any adapter's buffering and preserves its close behavior.
func ObserveReplicaStream(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	progress, ok := ctx.Value(replicaProgressKey{}).(func())
	if !ok || body == nil {
		return body
	}
	return replicaProgressStream{Reader: replicaProgressReader{Reader: body, progress: progress}, Closer: body}
}

type replicaProgressStream struct {
	io.Reader
	io.Closer
}

type replicaProgressReader struct {
	io.Reader
	progress func()
}

func (r replicaProgressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}

// BlobStorage addresses a blob by its name; the adapter computes the one path from it.
type BlobStorage interface {
	Stage(context.Context) (StagedBlob, error)
	Put(context.Context, string, StagedBlob) error
	Open(context.Context, string) (BlobReader, error)
}

// Blob is stored bytes: Name locates them on every target and in the cache, Hash and Size verify them, and neither is
// derived from the other.
type Blob struct {
	Name string
	Hash [32]byte
	Size int64
}

type FileByteCache interface {
	Open(context.Context, Blob, []BlobStorage) (BlobReader, error)
}

// CachedFileBlob is the ledger's answer for a cached blob name: its content hash.
type CachedFileBlob struct {
	Name string
	Hash [32]byte
}

// BlobStorages keeps the order of the named targets this process can reach.
func BlobStorages(targets []string, storages map[string]BlobStorage) []BlobStorage {
	sources := make([]BlobStorage, 0, len(targets))
	for _, name := range targets {
		if target, ok := storages[name]; ok {
			sources = append(sources, target)
		}
	}
	return sources
}
