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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func listedNames(t *testing.T, list func(context.Context, func(string) error) (int, error)) ([]string, int) {
	t.Helper()
	var names []string
	unexpected, err := list(t.Context(), func(name string) error {
		names = append(names, name)
		return nil
	})
	require.NoError(t, err)
	slices.Sort(names)
	return names, unexpected
}

// TestLocalNamesListsEveryBlobAtItsPath: the importer's inventory of a legacy fs replica sees every blob at its one path;
// stages and the legacy replication service's reserved keys hold no blob, and any other object is counted, never dropped.
func TestLocalNamesListsEveryBlobAtItsPath(t *testing.T) {
	root := t.TempDir()
	first, second := BlobNameForTest("first"), BlobNameForTest("second")
	WriteBlobForTest(t, root, first, []byte("one"))
	WriteBlobForTest(t, root, second, []byte("two"))
	for _, reserved := range []string{".stage-123", "_manifest/LATEST", "_preflight/probe", first[:2] + "/" + first[2:4] + "/upload.partial"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(reserved)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, reserved), nil, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "stray"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, BlobNameForTest("flat")), nil, 0o600), "a name outside its path")
	target, err := OpenLocal(t.Context(), root)
	require.NoError(t, err)
	names, unexpected := listedNames(t, target.Names)
	require.Equal(t, slices.Sorted(slices.Values([]string{first, second})), names)
	require.Equal(t, 2, unexpected)

	stop := errors.New("stop")
	_, err = target.Names(t.Context(), func(string) error { return stop })
	require.ErrorIs(t, err, stop)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = target.Names(canceled, func(string) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
}

// TestS3SourceListsAndReadsButNeverWrites: a legacy bucket is opened with its own credentials for the inventory and reads
// only; a denied listing is an error, so an inventory is never partial.
func TestS3SourceListsAndReadsButNeverWrites(t *testing.T) {
	name := BlobNameForTest("legacy")
	fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent,
		objects: map[string][]byte{blobKeyForTest(name): []byte("legacy"), "_manifest/LATEST": nil, "stray": nil}}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	credential := fixtureS3Credential()
	credential.SSE = nil
	source, err := NewS3Source(t.Context(), server.URL, "objects", credential)
	require.NoError(t, err, "a legacy source needs no write setting")
	names, unexpected := listedNames(t, source.Names)
	require.Equal(t, []string{name}, names)
	require.Equal(t, 1, unexpected)
	reader, err := source.Open(t.Context(), name)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "legacy", string(data))

	_, err = source.Stage(t.Context())
	require.ErrorIs(t, err, errReadOnlySource)
	local, err := NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	stage, err := local.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	require.ErrorIs(t, source.Put(t.Context(), name, stage), errReadOnlySource)
	fixture.mu.Lock()
	require.Zero(t, fixture.multipart+fixture.singles)
	require.Contains(t, fixture.objects, blobKeyForTest(name), "a source is never erased")
	fixture.listStatus = http.StatusForbidden
	fixture.mu.Unlock()
	_, err = source.Names(t.Context(), func(string) error { return nil })
	require.Error(t, err, "a denied listing fails the inventory")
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

// TestNamesStopsOnAnUnlistableTargetOrAFailedVisit: an inventory that cannot read a directory, or whose consumer stops,
// returns the error instead of a partial listing.
func TestNamesStopsOnAnUnlistableTargetOrAFailedVisit(t *testing.T) {
	root := t.TempDir()
	sealed := filepath.Join(root, "sealed")
	require.NoError(t, os.Mkdir(sealed, 0o700))
	require.NoError(t, os.Chmod(sealed, 0))           //nolint:gosec // a deliberately unlistable fixture directory
	t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) }) //nolint:gosec // restores owner access for cleanup
	target, err := OpenLocal(t.Context(), root)
	require.NoError(t, err)
	_, err = target.Names(t.Context(), func(string) error { return nil })
	require.ErrorIs(t, err, os.ErrPermission)

	name := BlobNameForTest("listed")
	fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent,
		objects: map[string][]byte{blobKeyForTest(name): nil}}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	source, err := NewS3Source(t.Context(), server.URL, "objects", fixtureS3Credential())
	require.NoError(t, err)
	stop := errors.New("stop")
	_, err = source.Names(t.Context(), func(string) error { return stop })
	require.ErrorIs(t, err, stop)
}

// TestS3PutFailsWhenTheExistingObjectCannotBeChecked: put-if-absent never uploads over an object it could not read back.
func TestS3PutFailsWhenTheExistingObjectCannotBeChecked(t *testing.T) {
	t.Parallel()
	fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusInternalServerError, deleteStatus: http.StatusNoContent}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	sink, _ := fixtureS3Sink(t, server.URL)
	stage, err := sink.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = io.WriteString(stage, "bytes")
	require.NoError(t, err)
	require.Error(t, sink.Put(t.Context(), BlobNameForTest("unchecked"), stage))
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Zero(t, fixture.multipart+fixture.singles)
}

// TestCacheRefusesAnInvalidBlobName: a cache entry path is computed only from a valid name.
func TestCacheRefusesAnInvalidBlobName(t *testing.T) {
	cache, err := NewCache(t.Context(), t.TempDir(), 64, fixtureCachePolicy(), NewCacheLedgerForTest())
	require.NoError(t, err)
	_, err = cache.Open(t.Context(), app.Blob{Name: "../escape", Size: 1}, nil)
	require.ErrorContains(t, err, "invalid blob name")
}
