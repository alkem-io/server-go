package files

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// importStorage writes every blob to its one path on every destination target: the legacy objects the migration verifies
// (legacy.go) and the new bytes the import creates.
type importStorage struct {
	targets []app.FileStorageTarget
	stores  map[string]app.BlobStorage
	stager  app.BlobStorage
	blobs   map[string]storedBlob // by content hash (hex)
	legacy  map[string]string     // legacy source key to content hash (hex): a lookup locator, never a blob name
}

// storedBlob is one committed blob of the import: its content hash, its name and its size.
type storedBlob struct {
	Hash string
	Name string
	Size int64
	svg  bool
}

func openStorage(ctx context.Context, targets []app.FileStorageTarget) (*importStorage, error) {
	credentials, err := config.LoadFileStorageCredentials()
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, errors.New("file storage needs a target")
	}
	s := &importStorage{targets: targets, stores: make(map[string]app.BlobStorage, len(targets)), blobs: map[string]storedBlob{}, legacy: map[string]string{}}
	for _, target := range targets {
		if target.Name == "" || s.stores[target.Name] != nil {
			return nil, errors.New("file storage target names must be nonempty and unique")
		}
		switch target.Kind {
		case "fs":
			s.stores[target.Name], err = storage.OpenLocal(ctx, target.Endpoint)
		case "s3":
			var stage *storage.Local
			stage, err = storage.NewLocal(ctx, os.TempDir())
			if err == nil {
				s.stores[target.Name], err = storage.NewS3(ctx, target.Endpoint, target.Bucket, credentials[target.Name], stage)
			}
		default:
			err = errors.New("unsupported storage adapter")
		}
		if err != nil {
			return nil, fmt.Errorf("open file storage target %q: %w", target.Name, err)
		}
	}
	s.stager = s.stores[targets[0].Name]
	return s, nil
}

// blob is the committed blob a legacy record's source key located.
func (s *importStorage) blob(key string) (storedBlob, bool) {
	hash, ok := s.legacy[key]
	return s.blobs[hash], ok
}

// store commits a verified stage once per content: bytes already committed reuse their blob, new bytes are written on
// every destination target at the name the naming function gave the stage, never the content hash or a legacy key.
func (s *importStorage) store(ctx context.Context, stage app.StagedBlob) (storedBlob, error) {
	digest := stage.Hash()
	hash := hex.EncodeToString(digest[:])
	if blob, ok := s.blobs[hash]; ok {
		return blob, nil
	}
	blob := storedBlob{Hash: hash, Name: stage.Name(), Size: stage.Size()}
	for _, target := range s.targets {
		if err := s.stores[target.Name].Put(ctx, blob.Name, stage); err != nil {
			return storedBlob{}, fmt.Errorf("write blob to file storage target %q: %w", target.Name, err)
		}
	}
	s.blobs[hash] = blob
	return blob, nil
}

func (s *importStorage) readPublishedBytes(ctx context.Context, hash string) ([]byte, error) {
	blob, ok := s.blobs[hash]
	if !ok {
		return nil, fmt.Errorf("document backing blob was not published")
	}
	reader, err := s.stager.Open(ctx, blob.Name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return io.ReadAll(reader)
}

func (s *importStorage) publishBytes(ctx context.Context, body []byte) (hash string, err error) {
	stage, err := s.stager.Stage(ctx)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, stage.Discard()) }()
	if _, err := io.Copy(stage, bytes.NewReader(body)); err != nil {
		return "", err
	}
	blob, err := s.store(ctx, stage)
	return blob.Hash, err
}

func fetchPicture(ctx context.Context, store app.BlobStorage, uri string) (app.StagedBlob, string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, "fetch_failed", nil
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "fetch_failed", nil
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, "fetch_failed", nil
	}
	stage, err := store.Stage(ctx)
	if err != nil {
		return nil, "", err
	}
	body := &fetchReader{Reader: response.Body}
	if _, err := io.Copy(stage, body); err != nil {
		cleanup := stage.Discard()
		if !errors.Is(err, body.failure) || ctx.Err() != nil || cleanup != nil {
			return nil, "", errors.Join(err, ctx.Err(), cleanup)
		}
		return nil, "fetch_failed", nil
	}
	return stage, "", nil
}

type fetchReader struct {
	io.Reader
	failure error
}

func (r *fetchReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.failure = errors.Join(err)
		err = r.failure
	}
	return n, err
}
