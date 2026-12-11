package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

// legacySettingsFile writes a legacy storage file naming volume and no replicas.
func legacySettingsFile(t *testing.T, volume string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy-storage.json")
	raw, err := json.Marshal(map[string]any{"volume": volume, "replicas": []any{}, "ledger_dsn_file": ""})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

// A volume object becomes a blob named by the naming function on every destination target, never at its legacy key;
// records find it by that key, a record whose key no source holds is source loss, and new equal bytes reuse its blob.
func TestLegacyVolumeObjectsMigrateToEveryTarget(t *testing.T) {
	volume, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "main", Kind: "fs", Endpoint: first}, {Name: "second", Kind: "fs", Endpoint: second}})
	require.NoError(t, err)
	data := []byte("exact original bytes\x00\xff\n")
	name, absentName := legacyName(data), strings.Repeat("0", 64)
	require.NoError(t, os.WriteFile(filepath.Join(volume, name), data, 0o600))
	counts := receipt.Report{}
	require.NoError(t, store.migrateLegacy(t.Context(), legacySettingsFile(t, volume), map[string]bool{name: true, absentName: true}, counts))
	result := Result{Losses: map[string][]uuid.UUID{}}
	original, absent := uuid.New(), uuid.New()
	files, lost := readOriginals(store, []file{{ID: original, Key: name}, {ID: absent, Key: absentName}}, &result)
	require.Len(t, files, 1)
	digest := sha256.Sum256(data)
	hash := hex.EncodeToString(digest[:])
	require.Equal(t, original, files[0].ID)
	require.Equal(t, hash, files[0].Hash)
	require.EqualValues(t, len(data), files[0].Size)
	require.Equal(t, map[uuid.UUID]string{absent: "source_bytes_unavailable"}, lost)
	require.Equal(t, []string{absentName}, counts["EXT02/legacy_missing"].SourceObjectKeys)
	blob, ok := store.blob(name)
	require.True(t, ok)
	require.NotEqual(t, name, blob.Name, "a legacy key only locates the source bytes; it is never a blob name")
	require.NoError(t, storage.ValidateBlobName(blob.Name))
	for _, root := range []string{first, second} {
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(storage.BlobPath(blob.Name)))) //nolint:gosec // validated name under a test target
		require.NoError(t, err)
		require.Equal(t, data, body)
		require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(storage.BlobPath(name))))
	}
	published, err := store.publishBytes(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, hash, published)
	require.Equal(t, map[string]storedBlob{hash: {Hash: hash, Name: blob.Name, Size: int64(len(data))}}, store.blobs,
		"bytes the import already holds keep their blob and its name")
}

// A volume object that cannot be read fails the migration: a read error never becomes source loss.
func TestLegacyVolumeReadErrorIsNotSourceLoss(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	volume := t.TempDir()
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "main", Kind: "fs", Endpoint: t.TempDir()}})
	require.NoError(t, err)
	data := []byte("unreadable legacy bytes")
	name := legacyName(data)
	require.NoError(t, os.WriteFile(filepath.Join(volume, name), data, 0o000))
	counts := receipt.Report{}
	err = store.migrateLegacy(t.Context(), legacySettingsFile(t, volume), map[string]bool{name: true}, counts)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, counts["EXT02/legacy_missing"].SourceObjectKeys)
	require.Empty(t, counts["EXT02/legacy_unverified"].SourceObjectKeys)
}

func TestStorageTargetConfigurationFailsBeforeReading(t *testing.T) {
	t.Setenv("FILE_STORAGE_CREDENTIALS", "{}")
	_, err := openStorage(t.Context(), nil)
	require.ErrorContains(t, err, "file storage needs a target")
	target := app.FileStorageTarget{Name: "one", Kind: "fs", Endpoint: t.TempDir()}
	_, err = openStorage(t.Context(), []app.FileStorageTarget{target, target})
	require.ErrorContains(t, err, "nonempty and unique")
	other := target
	other.Endpoint = t.TempDir()
	_, err = openStorage(t.Context(), []app.FileStorageTarget{target, other})
	require.ErrorContains(t, err, "nonempty and unique")
	missing := target
	missing.Endpoint = filepath.Join(t.TempDir(), "unmounted")
	_, err = openStorage(t.Context(), []app.FileStorageTarget{missing})
	require.ErrorContains(t, err, `open file storage target "one"`)
	require.NoDirExists(t, missing.Endpoint, "a missing destination is refused, never created")
	unknown := target
	unknown.Kind = "unsupported"
	_, err = openStorage(t.Context(), []app.FileStorageTarget{unknown})
	require.ErrorContains(t, err, "unsupported")
	s3 := target
	s3.Kind, s3.Endpoint, s3.Bucket = "s3", "https://storage.invalid", "bucket"
	_, err = openStorage(t.Context(), []app.FileStorageTarget{s3})
	require.Error(t, err)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "not json")
	_, err = openStorage(t.Context(), []app.FileStorageTarget{target})
	require.ErrorContains(t, err, "target-keyed object")
}

// New bytes (rewrites, inline bodies, fetched pictures) publish at the naming function's name: an equal object there is
// reused, different bytes or an unreadable path fail the import instead of being overwritten.
func TestPublishNeverOverwritesAnExistingName(t *testing.T) {
	root := t.TempDir()
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "main", Kind: "fs", Endpoint: root}})
	require.NoError(t, err)
	body := []byte("new bytes")
	stage, err := store.stager.Stage(t.Context())
	require.NoError(t, err)
	_, err = stage.Write(body)
	require.NoError(t, err)
	name := stage.Name()
	require.NoError(t, stage.Discard())
	path := filepath.Join(root, filepath.FromSlash(storage.BlobPath(name)))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("other bytes"), 0o600))
	_, err = store.publishBytes(t.Context(), body)
	require.ErrorContains(t, err, `write blob to file storage target "main"`)
	kept, err := os.ReadFile(path) //nolint:gosec // validated name under a test target
	require.NoError(t, err)
	require.Equal(t, []byte("other bytes"), kept)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))
	_, err = store.publishBytes(t.Context(), body)
	require.Error(t, err)

	_, err = (&importStorage{stager: failingStorage{BlobStorage: store.stager, writeError: os.ErrPermission}}).publishBytes(t.Context(), body)
	require.ErrorIs(t, err, os.ErrPermission)
	broken := t.TempDir()
	brokenStore, err := storage.NewLocal(t.Context(), broken)
	require.NoError(t, err)
	require.NoError(t, os.Remove(broken))
	_, err = (&importStorage{stager: brokenStore}).publishBytes(t.Context(), body)
	require.Error(t, err)
}

// memorySource is a legacy source over fixed objects.
func memorySource(area string, volume bool, objects map[string][]byte) legacySource {
	listed := map[string]bool{}
	for name := range objects {
		listed[name] = true
	}
	return legacySource{area: area, volume: volume, listed: listed, fetch: func(_ context.Context, name string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(objects[name])), nil
	}}
}

// The volume copy is what legacy serves, so it wins over any replica copy; a replica copy is used only for an object the
// volume lacks and only once it verifies. Two legacy keys holding the same bytes locate one blob.
func TestLegacySourcesVolumeFirstAndOneBlobPerContent(t *testing.T) {
	served, replicaOnly := []byte("bytes the volume serves"), []byte("bytes only a replica holds")
	name, replicaName := legacyName(served), legacyName(replicaOnly)
	root := t.TempDir()
	store, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "main", Kind: "fs", Endpoint: root}})
	require.NoError(t, err)
	counts := receipt.Report{}
	sources := []legacySource{
		memorySource("EXT02/legacy_volume", true, map[string][]byte{name: served}),
		memorySource("EXT02/legacy_replica/r", false, map[string][]byte{name: []byte("a stale replica copy"), replicaName: replicaOnly}),
	}
	require.NoError(t, store.migrateInventory(t.Context(), []string{name, replicaName}, sources, map[string]bool{}, map[string]bool{}, counts))
	for key, body := range map[string][]byte{name: served, replicaName: replicaOnly} {
		blob, ok := store.blob(key)
		require.True(t, ok)
		stored, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(storage.BlobPath(blob.Name)))) //nolint:gosec // validated name under a test target
		require.NoError(t, err)
		require.Equal(t, body, stored)
	}
	require.EqualValues(t, 1, counts["EXT02/legacy_volume"].Written)
	require.EqualValues(t, 1, counts["EXT02/legacy_replica/r"].Written)
	require.EqualValues(t, 2, counts["EXT02/legacy_blobs_without_file_record"].Written)

	duplicate := legacyName([]byte("a name minted for other bytes"))
	twice := []legacySource{memorySource("EXT02/legacy_volume", true, map[string][]byte{name: served, duplicate: served})}
	other, err := openStorage(t.Context(), []app.FileStorageTarget{{Name: "main", Kind: "fs", Endpoint: t.TempDir()}})
	require.NoError(t, err)
	require.NoError(t, other.migrateInventory(t.Context(), slices.Sorted(maps.Keys(twice[0].listed)), twice, map[string]bool{}, map[string]bool{}, receipt.Report{}))
	first, _ := other.blob(name)
	second, _ := other.blob(duplicate)
	require.Equal(t, first, second)
	require.Len(t, other.blobs, 1)
}

func TestFetchOnceAndTargetFailureIsNotSourceLoss(t *testing.T) {
	// A stalled source must end as fetch_failed; the production length of the wait (10 s) is not the property.
	timeout := pictureFetchTimeout
	pictureFetchTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pictureFetchTimeout = timeout })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/truncated" {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
			return
		}
		if r.URL.Path == "/stalled" {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("source response"))
	}))
	defer server.Close()
	store, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	stage, reason, err := fetchPicture(t.Context(), store, server.URL)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, stage.Discard())
	stage, reason, err = fetchPicture(t.Context(), store, server.URL+"/missing")
	require.NoError(t, err)
	require.Nil(t, stage)
	require.Equal(t, "fetch_failed", reason)
	broken := t.TempDir()
	brokenStore, err := storage.NewLocal(t.Context(), broken)
	require.NoError(t, err)
	require.NoError(t, os.Remove(broken))
	stage, reason, err = fetchPicture(t.Context(), brokenStore, server.URL)
	require.Error(t, err)
	require.Nil(t, stage)
	require.Empty(t, reason)
	for _, path := range []string{"/truncated", "/stalled"} {
		stage, reason, err = fetchPicture(t.Context(), store, server.URL+path)
		require.NoError(t, err)
		require.Nil(t, stage)
		require.Equal(t, "fetch_failed", reason)
	}
	_, reason, err = fetchPicture(t.Context(), store, "://not-a-url")
	require.NoError(t, err)
	require.Equal(t, "fetch_failed", reason)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, reason, err = fetchPicture(cancelled, store, server.URL)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, reason)
	_, reason, err = importPicture(cancelled, &importStorage{stager: store}, reference{URI: server.URL})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, reason)
	_, reason, err = fetchPicture(t.Context(), failingStorage{BlobStorage: store, writeError: os.ErrPermission}, server.URL)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, reason)
}

type failingStorage struct {
	app.BlobStorage
	writeError error
}

func (s failingStorage) Stage(ctx context.Context) (app.StagedBlob, error) {
	stage, err := s.BlobStorage.Stage(ctx)
	if err != nil || s.writeError == nil {
		return stage, err
	}
	return failingStage{StagedBlob: stage, failure: s.writeError}, nil
}

type failingStage struct {
	app.StagedBlob
	failure error
}

func (s failingStage) Write([]byte) (int, error) { return 0, s.failure }
