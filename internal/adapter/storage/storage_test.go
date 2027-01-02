package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func fixtureCachePolicy() app.FileCachePolicy {
	return app.FileCachePolicy{MaxResidence: time.Hour, ReconcileInterval: time.Minute}
}

func fixtureSeedBlob(t *testing.T, target *Local, data string) app.Blob {
	t.Helper()
	blob := BlobForTest(data)
	stage, err := target.Stage(t.Context())
	require.NoError(t, err)
	_, err = io.WriteString(stage, data)
	require.NoError(t, err)
	require.NoError(t, target.Put(t.Context(), blob.Name, stage))
	require.NoError(t, stage.Discard())
	return blob
}

func fixtureCacheRead(t *testing.T, cache *Cache, blob app.Blob, data string, sources []app.BlobStorage) {
	t.Helper()
	reader, err := cache.Open(t.Context(), blob, sources)
	require.NoError(t, err)
	actual, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, data, string(actual))
}

func fixtureRestoreDirectory(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Chmod(path, 0o700)) //nolint:gosec // a private fixture directory requires owner search permission
}

func fixtureDirectoryMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	t.Cleanup(func() { fixtureRestoreDirectory(t, path) })
	require.NoError(t, os.Chmod(path, mode))
}

func TestCacheConstructionRefusesUnusableFilesystem(t *testing.T) {
	t.Run("configured directory is a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, []byte("occupied"), 0o600))
		cache, err := NewCache(t.Context(), path, 4, fixtureCachePolicy(), &CacheLedgerForTest{})
		require.Error(t, err)
		require.Nil(t, cache)
	})
	t.Run("restore cannot enumerate directory", func(t *testing.T) {
		directory := t.TempDir()
		fixtureDirectoryMode(t, directory, 0o300)
		cache, err := NewCache(t.Context(), directory, 4, fixtureCachePolicy(), &CacheLedgerForTest{})
		require.ErrorIs(t, err, os.ErrPermission)
		require.Nil(t, cache)
	})
}

func TestCacheRestoreRefusesPermissionFaultsWithoutDeletingData(t *testing.T) {
	for _, scenario := range []string{"metadata denied", "expired undeletable", "corrupt undeletable", "over limit undeletable"} {
		t.Run(scenario, func(t *testing.T) {
			directory := t.TempDir()
			one, two := BlobForTest("one"), BlobForTest("two")
			ledger := NewCacheLedgerForTest(one, two)
			path := WriteBlobForTest(t, directory, one.Name, []byte("one"))
			shards, mode := []string{filepath.Dir(path)}, os.FileMode(0o500)
			switch scenario {
			case "metadata denied":
				mode = 0o400
			case "expired undeletable":
				old := time.Now().Add(-2 * time.Hour)
				require.NoError(t, os.Chtimes(path, old, old))
			case "corrupt undeletable":
				require.NoError(t, os.WriteFile(path, []byte("bad"), 0o600))
			case "over limit undeletable":
				shards = append(shards, filepath.Dir(WriteBlobForTest(t, directory, two.Name, []byte("two"))))
			}
			for _, shard := range shards {
				fixtureDirectoryMode(t, shard, mode)
			}
			cache, err := NewCache(t.Context(), directory, 4, fixtureCachePolicy(), ledger)
			require.ErrorIs(t, err, os.ErrPermission)
			require.Nil(t, cache, "a partially restored cache must never be published")
			for _, shard := range shards {
				fixtureRestoreDirectory(t, shard)
			}
			require.FileExists(t, path, "refused startup must preserve the object whose deletion failed")
			cache, err = NewCache(t.Context(), directory, 4, fixtureCachePolicy(), ledger)
			require.NoError(t, err, "repairing filesystem permissions must permit a clean retry")
			require.NotNil(t, cache)
		})
	}
	t.Run("unrelated subdirectory survives", func(t *testing.T) {
		directory := t.TempDir()
		nested := filepath.Join(directory, "unrelated", "file")
		require.NoError(t, os.MkdirAll(filepath.Dir(nested), 0o700))
		require.NoError(t, os.WriteFile(nested, []byte("not cache data"), 0o600))
		cache, err := NewCache(t.Context(), directory, 4, fixtureCachePolicy(), &CacheLedgerForTest{})
		require.NoError(t, err)
		require.NotNil(t, cache)
		actual, err := os.ReadFile(nested) //nolint:gosec // path is inside this test's private temporary directory
		require.NoError(t, err)
		require.Equal(t, "not cache data", string(actual))
	})
}

func TestCacheReadOnlyStageAndCancelledOpenFailClosed(t *testing.T) {
	source, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, source, "source bytes")
	sources := []app.BlobStorage{source}
	directory := t.TempDir()
	cache, err := NewCache(t.Context(), directory, 64, fixtureCachePolicy(), &CacheLedgerForTest{})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reader, err := cache.Open(ctx, blob, sources)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, reader)
	fixtureDirectoryMode(t, directory, 0o500)
	reader, err = cache.Open(t.Context(), blob, sources)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, reader)
	fixtureRestoreDirectory(t, directory)
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "failed stage cannot install partial bytes")
	fixtureCacheRead(t, cache, blob, "source bytes", sources)
}

func fixtureBlockObjectDeletion(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "foreign-entry"), []byte("must not erase recursively"), 0o600))
}

func TestCacheEvictionAndReconciliationRefuseUndeletableObject(t *testing.T) {
	for _, scenario := range []string{"byte limit", "unknown", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			source, err := NewLocal(t.Context(), t.TempDir())
			require.NoError(t, err)
			one := fixtureSeedBlob(t, source, "one")
			directory := t.TempDir()
			ledger := NewCacheLedgerForTest(one, BlobForTest("two"))
			cache, err := NewCache(t.Context(), directory, 4, fixtureCachePolicy(), ledger)
			require.NoError(t, err)
			fixtureCacheRead(t, cache, one, "one", []app.BlobStorage{source})
			blocked := BlobFileForTest(directory, one.Name)
			fixtureBlockObjectDeletion(t, blocked)
			switch scenario {
			case "byte limit":
				reader, err := cache.Open(t.Context(), fixtureSeedBlob(t, source, "two"), []app.BlobStorage{source})
				require.Error(t, err)
				require.Nil(t, reader)
			case "unknown":
				delete(ledger.Blobs, one.Name)
				require.Error(t, cache.Reconcile(t.Context()))
			case "expired":
				cache.mu.Lock()
				element := cache.entries[one.Name]
				entry := element.Value.(cacheEntry)
				entry.createdAt = time.Now().Add(-cache.policy.MaxResidence)
				element.Value = entry
				cache.mu.Unlock()
				require.Error(t, cache.Reconcile(t.Context()))
			}
			require.FileExists(t, filepath.Join(blocked, "foreign-entry"), "eviction may not recursively delete a replaced path")
			require.NoError(t, os.RemoveAll(blocked))
			if scenario == "byte limit" {
				delete(ledger.Blobs, one.Name)
			}
			require.NoError(t, cache.Reconcile(t.Context()))
			cache.mu.Lock()
			_, present := cache.entries[one.Name]
			cache.mu.Unlock()
			require.False(t, present, "a regular retry evicts the entry after the unlink fault clears")
		})
	}
}

type fixtureStorageSource struct {
	app.BlobStorage
	before func()
	wrap   func(app.BlobReader) app.BlobReader
}

func (s fixtureStorageSource) Open(ctx context.Context, name string) (app.BlobReader, error) {
	if s.before != nil {
		s.before()
	}
	reader, err := s.BlobStorage.Open(ctx, name)
	if err == nil && s.wrap != nil {
		reader = s.wrap(reader)
	}
	return reader, err
}

type fixtureClosingReader struct {
	app.BlobReader
	after func() error
}

func (r fixtureClosingReader) Close() error { return errors.Join(r.BlobReader.Close(), r.after()) }

func TestCacheInstallationLossDoesNotPublishAReader(t *testing.T) {
	source, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, source, "lost after install")
	directory := t.TempDir()
	cache, err := NewCache(t.Context(), directory, 64, fixtureCachePolicy(), &CacheLedgerForTest{})
	require.NoError(t, err)
	installed := BlobFileForTest(directory, blob.Name)
	var removed atomic.Bool
	storage := fixtureStorageSource{BlobStorage: source, wrap: func(r app.BlobReader) app.BlobReader {
		return fixtureClosingReader{BlobReader: r, after: func() error {
			err := os.Remove(installed)
			removed.Store(err == nil)
			return err
		}}
	}}
	reader, err := cache.Open(t.Context(), blob, []app.BlobStorage{storage})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, reader)
	require.True(t, removed.Load(), "the real installed object must disappear before bookkeeping")
	require.NoFileExists(t, installed)
	stages, err := filepath.Glob(filepath.Join(directory, ".stage-*"))
	require.NoError(t, err)
	require.Empty(t, stages, "the temporary stage must also be removed")
}

func fixtureS3Credential() config.FileStorageCredential {
	return config.FileStorageCredential{AccessKey: "fixture", SecretKey: "secret", Region: "us-east-1", SSE: new(false)}
}

func fixtureS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<Error><Code>`+code+`</Code><Message>fixture refusal</Message></Error>`)
}

func fixtureS3Server(t *testing.T, object http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodHead && strings.Trim(request.URL.Path, "/") == "objects" {
			w.WriteHeader(http.StatusOK)
			return
		}
		object(w, request)
	}))
	t.Cleanup(server.Close)
	return server
}

func fixtureS3Sink(t *testing.T, endpoint string) (*S3, *Local) {
	t.Helper()
	local, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	sink, err := NewS3(t.Context(), endpoint, "objects", fixtureS3Credential(), local)
	require.NoError(t, err)
	return sink, local
}

func TestS3StartupRefusesCancellationInvalidOriginsAndCredentials(t *testing.T) {
	local, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewS3(ctx, "http://localhost", "objects", fixtureS3Credential(), local)
	require.ErrorIs(t, err, context.Canceled)
	for _, endpoint := range []string{"%", "ftp://localhost", "http://", "http://user:secret@localhost", "http://localhost/path", "http://localhost?query=1", "http://localhost#fragment", "http://-invalid.example"} {
		t.Run(endpoint, func(t *testing.T) {
			sink, err := NewS3(t.Context(), endpoint, "objects", fixtureS3Credential(), local)
			require.Error(t, err)
			require.Nil(t, sink)
		})
	}
	for _, field := range []string{"access key", "secret key", "region"} {
		t.Run(field, func(t *testing.T) {
			credential := fixtureS3Credential()
			switch field {
			case "access key":
				credential.AccessKey = ""
			case "secret key":
				credential.SecretKey = ""
			case "region":
				credential.Region = ""
			}
			sink, err := NewS3(t.Context(), "http://localhost", "objects", credential, local)
			require.Error(t, err)
			require.Nil(t, sink)
		})
	}
}

func TestS3StartupRequiresReachableAuthorizedBucket(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer server.Close()
			local, err := NewLocal(t.Context(), t.TempDir())
			require.NoError(t, err)
			sink, err := NewS3(t.Context(), server.URL, "objects", fixtureS3Credential(), local)
			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrNotExist, "a missing or denied bucket is not a missing object")
			require.Nil(t, sink)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		local, err := NewLocal(t.Context(), t.TempDir())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		sink, err := NewS3(ctx, server.URL, "objects", fixtureS3Credential(), local)
		require.Error(t, err)
		require.Nil(t, sink)
	})
}

func TestS3RejectsInvalidNamesAndClosedOrDamagedStage(t *testing.T) {
	var probes, requests atomic.Int32
	server := fixtureS3Server(t, func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodHead {
			probes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	})
	sink, local := fixtureS3Sink(t, server.URL)
	stage, err := local.Stage(t.Context())
	require.NoError(t, err)
	_, err = io.WriteString(stage, "bytes")
	require.NoError(t, err)
	name := BlobNameForTest("bytes")
	for _, invalid := range []string{"../escape", "/absolute", `bad\path`, "damaged", strings.ToUpper(name), name[:63]} {
		require.Error(t, sink.Put(t.Context(), invalid, stage))
		reader, err := sink.Open(t.Context(), invalid)
		require.Error(t, err)
		require.Nil(t, reader)
	}
	require.Zero(t, probes.Load()+requests.Load(), "an invalid name never reaches S3")
	entries, err := os.ReadDir(local.directory)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, os.Truncate(filepath.Join(local.directory, entries[0].Name()), 0))
	require.Error(t, sink.Put(t.Context(), name, stage), "damaged source must fail before starting an upload")
	require.NoError(t, stage.Discard())
	require.ErrorIs(t, sink.Put(t.Context(), name, stage), os.ErrClosed)
	require.Zero(t, requests.Load(), "damaged or closed local staging never starts an upload")
}

func TestS3PutRefusalsNeverCompleteAnUpload(t *testing.T) {
	for _, data := range []string{"", "nonempty bytes"} {
		t.Run(data, func(t *testing.T) {
			server := fixtureS3Server(t, func(w http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodHead {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = io.Copy(io.Discard, request.Body)
				fixtureS3Error(w, http.StatusForbidden, "AccessDenied")
			})
			sink, _ := fixtureS3Sink(t, server.URL)
			stage, err := sink.Stage(t.Context())
			require.NoError(t, err)
			_, err = io.WriteString(stage, data)
			require.NoError(t, err)
			err = sink.Put(t.Context(), BlobNameForTest("refused"), stage)
			var refusal minio.ErrorResponse
			require.ErrorAs(t, err, &refusal, "the refusal stays matchable behind the bucket and key")
			require.Equal(t, "AccessDenied", refusal.Code)
			require.NoError(t, stage.Discard())
		})
	}
}

func TestS3ReadOutageAndCancellationStopCacheFallback(t *testing.T) {
	t.Run("server unavailable", func(t *testing.T) {
		server := fixtureS3Server(t, func(w http.ResponseWriter, _ *http.Request) {
			fixtureS3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable")
		})
		sink, _ := fixtureS3Sink(t, server.URL)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		reader, err := sink.Open(ctx, BlobNameForTest("unavailable"))
		require.Error(t, err)
		require.NotErrorIs(t, err, os.ErrNotExist)
		require.Nil(t, reader)
	})
	t.Run("cancelled remote read does not open another replica", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		server := fixtureS3Server(t, func(w http.ResponseWriter, _ *http.Request) { cancel(); w.WriteHeader(http.StatusServiceUnavailable) })
		sink, _ := fixtureS3Sink(t, server.URL)
		local, err := NewLocal(t.Context(), t.TempDir())
		require.NoError(t, err)
		blob := fixtureSeedBlob(t, local, "fallback")
		var opens atomic.Int32
		fallback := fixtureStorageSource{BlobStorage: local, before: func() { opens.Add(1) }}
		cache, err := NewCache(t.Context(), t.TempDir(), 1, fixtureCachePolicy(), &CacheLedgerForTest{})
		require.NoError(t, err)
		reader, err := cache.Open(ctx, blob, []app.BlobStorage{sink, fallback})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, reader)
		require.Zero(t, opens.Load(), "cancelled request must not consume another replica")
	})
}

func TestCacheStartupReconciliationRefusesUnlinkFailure(t *testing.T) {
	directory := t.TempDir()
	blob := BlobForTest("unknown")
	path := WriteBlobForTest(t, directory, blob.Name, []byte("unknown"))
	fixtureDirectoryMode(t, filepath.Dir(path), 0o500)
	ledger := NewCacheLedgerForTest()
	cache, err := NewCache(t.Context(), directory, 64, fixtureCachePolicy(), ledger)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, cache, "unknown bytes may not be served by a partially initialized cache")
	require.FileExists(t, path)
	fixtureRestoreDirectory(t, filepath.Dir(path))
	cache, err = NewCache(t.Context(), directory, 64, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	require.NotNil(t, cache)
	require.NoFileExists(t, path, "successful startup must evict the unknown cache entry before serving")
}

func TestS3InterruptedUploadNeverCompletes(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	var completed atomic.Int32
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := fixtureS3Server(t, func(w http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		switch {
		case request.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case request.Method == http.MethodPost && request.URL.Query().Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>objects</Bucket><Key>interrupted</Key><UploadId>upload</UploadId></InitiateMultipartUploadResult>`)
		case request.Method == http.MethodPut:
			startedOnce.Do(func() { close(started) })
			select {
			case <-request.Context().Done():
			case <-release:
			}
		case request.Method == http.MethodPost:
			completed.Add(1)
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>objects</Bucket><Key>interrupted</Key><ETag>"complete"</ETag></CompleteMultipartUploadResult>`)
		case request.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	sink, _ := fixtureS3Sink(t, server.URL)
	stage, err := sink.Stage(t.Context())
	require.NoError(t, err)
	_, err = io.WriteString(stage, "real staged upload")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	result := make(chan error, 1)
	t.Cleanup(func() { cancel(); unblock() })
	go func(ctx context.Context) { result <- sink.Put(ctx, BlobNameForTest("interrupted"), stage) }(ctx)
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		unblock()
	}
	err = <-result
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, completed.Load(), "cancelled upload may not send multipart completion")
	unblock()
	require.NoError(t, stage.Discard())
}

func TestCacheLiveResidenceExpiryRefillsVerifiedBytes(t *testing.T) {
	source, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, source, "aging cache")
	var opens atomic.Int32
	storage := fixtureStorageSource{BlobStorage: source, before: func() { opens.Add(1) }}
	directory := t.TempDir()
	policy := fixtureCachePolicy()
	policy.MaxResidence = time.Second
	cache, err := NewCache(t.Context(), directory, 64, policy, &CacheLedgerForTest{})
	require.NoError(t, err)
	sources := []app.BlobStorage{storage}
	fixtureCacheRead(t, cache, blob, "aging cache", sources)
	require.FileExists(t, BlobFileForTest(directory, blob.Name))
	require.EqualValues(t, 1, opens.Load())
	timer := time.NewTimer(policy.MaxResidence)
	defer timer.Stop()
	<-timer.C
	fixtureCacheRead(t, cache, blob, "aging cache", sources)
	require.EqualValues(t, 2, opens.Load(), "an aged in-memory entry must be evicted and freshly verified without restarting")
	require.FileExists(t, BlobFileForTest(directory, blob.Name))
}

func TestCacheOversizedAbsentSourcesCannotReturnAReader(t *testing.T) {
	directory := t.TempDir()
	cache, err := NewCache(t.Context(), directory, 1, fixtureCachePolicy(), &CacheLedgerForTest{})
	require.NoError(t, err)
	blob := BlobForTest("absent oversized bytes")
	var opens atomic.Int32
	sources := make([]app.BlobStorage, 0, 2)
	for range 2 {
		local, err := NewLocal(t.Context(), t.TempDir())
		require.NoError(t, err)
		sources = append(sources, fixtureStorageSource{BlobStorage: local, before: func() { opens.Add(1) }})
	}
	reader, err := cache.Open(t.Context(), blob, sources)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, reader)
	require.EqualValues(t, 2, opens.Load(), "an oversized request must exhaust actual replicas before refusing")
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "oversized source exhaustion must not stage or certify cache data")
}

func TestCacheUnreadableSourceCannotInstallBytes(t *testing.T) {
	sourceDirectory := t.TempDir()
	source, err := NewLocal(t.Context(), sourceDirectory)
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, source, "source permission revoked")
	path := BlobFileForTest(sourceDirectory, blob.Name)
	t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
	require.NoError(t, os.Chmod(path, 0))
	directory := t.TempDir()
	cache, err := NewCache(t.Context(), directory, 64, fixtureCachePolicy(), &CacheLedgerForTest{})
	require.NoError(t, err)
	sources := []app.BlobStorage{source}
	reader, err := cache.Open(t.Context(), blob, sources)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, reader)
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "a source permission failure cannot install or certify cache bytes")
	require.NoError(t, os.Chmod(path, 0o600))
	fixtureCacheRead(t, cache, blob, "source permission revoked", sources)
}

func TestVariantSharesFillBudgetAndCleanupWithOriginals(t *testing.T) {
	ctx := t.Context()
	target, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, target, "original")
	sources := []app.BlobStorage{target}
	directory := t.TempDir()
	ledger := NewCacheLedgerForTest(blob)
	cache, err := NewCache(ctx, directory, 9, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	var calls atomic.Int32
	started, resume := make(chan struct{}, 1), make(chan struct{})
	scale := func(ctx context.Context, _ io.Reader, out io.Writer, _ app.ImageLevel) (bool, error) {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-resume:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		_, err := io.WriteString(out, "small")
		return true, err
	}
	type outcome struct {
		rendered bool
		content  string
		err      error
	}
	done := make(chan outcome, 2)
	read := func() {
		reader, resized, err := cache.OpenVariant(ctx, "small", blob, sources, scale)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		buf, err := io.ReadAll(reader)
		done <- outcome{rendered: resized, content: string(buf), err: errors.Join(err, reader.Close())}
	}
	go read()
	<-started
	go read()
	close(resume)
	for range 2 {
		require.Equal(t, outcome{rendered: true, content: "small"}, <-done)
	}
	require.EqualValues(t, 1, calls.Load())
	variant := filepath.Join(directory, "small", BlobPath(blob.Name))
	require.FileExists(t, variant)
	require.NoFileExists(t, filepath.Join(directory, BlobPath(blob.Name)), "the original was evicted to stay within the shared cap")

	reopened, err := NewCache(ctx, directory, 9, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	r, resized, err := reopened.OpenVariant(ctx, "small", blob, sources, scale)
	require.NoError(t, err)
	require.True(t, resized)
	require.NoError(t, r.Close())
	require.EqualValues(t, 1, calls.Load(), "restored variant is a hit")
	delete(ledger.Blobs, blob.Name)
	require.NoError(t, reopened.Reconcile(ctx))
	require.NoFileExists(t, variant)
}

func TestVariantCanServeTheOriginalWhenLocalStorageCannotHoldIt(t *testing.T) {
	ctx := t.Context()
	target, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, target, "source")
	sources := []app.BlobStorage{target}
	makeVariant := func(context.Context, io.Reader, io.Writer, app.ImageLevel) (bool, error) {
		t.Error("a cache path unavailable for publication should not render")
		return false, nil
	}
	for _, limit := range []int64{0, 64} {
		dir := t.TempDir()
		cache, err := NewCache(ctx, dir, limit, fixtureCachePolicy(), NewCacheLedgerForTest(blob))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "card"), nil, 0o600))
		reader, sized, err := cache.OpenVariant(ctx, "card", blob, sources, makeVariant)
		require.NoError(t, err)
		require.False(t, sized)
		body, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, "source", string(body))
	}
	cache, err := NewCache(ctx, t.TempDir(), 64, fixtureCachePolicy(), NewCacheLedgerForTest())
	require.NoError(t, err)
	_, _, err = cache.OpenVariant(ctx, "small", app.Blob{Name: "bad"}, nil, makeVariant)
	require.ErrorContains(t, err, "invalid blob name")
	_, _, err = cache.OpenVariant(ctx, "small", blob, nil, makeVariant)
	require.ErrorContains(t, err, "no present replica")
}

// A level's copy is kept, so it is made only from the stored original: a warm cached original that no longer matches its hash
// and size (changed on disk after its verified write) builds no copy and fails the read, even when the downscale stops early.
func TestVariantIsNotBuiltFromACachedOriginalThatChanged(t *testing.T) {
	ctx := t.Context()
	target, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, target, "original pixels")
	sources := []app.BlobStorage{target}
	directory := t.TempDir()
	cache, err := NewCache(ctx, directory, 64, fixtureCachePolicy(), NewCacheLedgerForTest(blob))
	require.NoError(t, err)
	warm, err := cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	_, err = io.ReadAll(warm)
	require.NoError(t, errors.Join(err, warm.Close()))
	cached := filepath.Join(directory, BlobPath(blob.Name))
	require.NoError(t, os.WriteFile(cached, []byte("original PIXELS"), 0o600), "same length, other bytes")
	head := func(_ context.Context, in io.Reader, out io.Writer, _ app.ImageLevel) (bool, error) {
		_, err := io.ReadFull(in, make([]byte, 4)) // a downscale may stop before the end of its source
		if err == nil {
			_, err = io.WriteString(out, "small")
		}
		return true, err
	}
	_, _, err = cache.OpenVariant(ctx, "small", blob, sources, head)
	require.ErrorContains(t, err, "hash or size mismatch")
	require.NoFileExists(t, filepath.Join(directory, "small", BlobPath(blob.Name)), "no copy of the changed original is kept")
}

func TestVariantWithinBudgetReusesTheVerifiedOriginal(t *testing.T) {
	ctx := t.Context()
	target, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := fixtureSeedBlob(t, target, "original pixels")
	directory := t.TempDir()
	cache, err := NewCache(ctx, directory, 64, fixtureCachePolicy(), NewCacheLedgerForTest(blob))
	require.NoError(t, err)
	var calls atomic.Int32
	withinBudget := func(context.Context, io.Reader, io.Writer, app.ImageLevel) (bool, error) {
		calls.Add(1)
		return false, nil
	}
	for _, level := range []string{"card", "card", "small", "small", "card", "screen", "screen"} {
		source, scaled, err := cache.OpenVariant(ctx, level, blob, []app.BlobStorage{target}, withinBudget)
		require.NoError(t, err)
		require.False(t, scaled)
		body, err := io.ReadAll(source)
		require.NoError(t, err)
		require.NoError(t, source.Close())
		require.Equal(t, "original pixels", string(body))
		require.NoFileExists(t, filepath.Join(directory, level, BlobPath(blob.Name)))
	}
	require.EqualValues(t, 3, calls.Load(), "each level measures the original once")
}

// TestStageNameIsTheNamingFunctionOfTheStagedBytes: a native blob's name comes from the naming function over the staged
// bytes (today their lowercase hex SHA-256), computed beside the content hash, not copied from it.
func TestStageNameIsTheNamingFunctionOfTheStagedBytes(t *testing.T) {
	local, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	stage, err := local.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = io.WriteString(stage, "native bytes")
	require.NoError(t, err)
	digest := sha256.Sum256([]byte("native bytes"))
	require.Equal(t, hex.EncodeToString(digest[:]), stage.Name())
	require.NoError(t, ValidateBlobName(stage.Name()))
	require.NoError(t, local.Put(t.Context(), stage.Name(), stage))
	_, err = os.Stat(BlobFileForTest(local.directory, stage.Name()))
	require.NoError(t, err, "the native blob lives at its name's path")
}

// TestCacheRefusesAnInvalidBlobName: a cache entry path is computed only from a valid name.
func TestCacheRefusesAnInvalidBlobName(t *testing.T) {
	cache, err := NewCache(t.Context(), t.TempDir(), 64, fixtureCachePolicy(), NewCacheLedgerForTest())
	require.NoError(t, err)
	_, err = cache.Open(t.Context(), app.Blob{Name: "../escape", Size: 1}, nil)
	require.ErrorContains(t, err, "invalid blob name")
}
