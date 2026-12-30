package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Adapted from the source sink's S3-over-HTTP storeStub and missing-bucket probes. Reads answer objectStatus for every key
// when it is not 200, otherwise only the seeded objects exist; uploads are counted (with their SSE request header), never
// stored, since minio streams aws-chunked bodies.
type s3Fixture struct {
	mu           sync.Mutex
	bucketStatus int
	objectStatus int
	deleteStatus int
	multipart    int
	completes    int
	singles      int
	keys         []string
	encryption   []string
	objects      map[string][]byte
	listStatus   int
	putStatus    int
	removed      []string
}

func blobKeyForTest(name string) string { return name[:2] + "/" + name[2:4] + "/" + name }

func (s *s3Fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/objects/")
	if r.Method == http.MethodHead && (r.URL.Path == "/objects/" || r.URL.Path == "/objects") {
		w.WriteHeader(s.bucketStatus)
		return
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		s.list(w)
		return
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		s.upload(w, r, key)
	case http.MethodHead:
		s.object(w, key)
	case http.MethodGet:
		if data, ok := s.object(w, key); ok {
			_, _ = w.Write(data)
		}
	case http.MethodDelete:
		s.remove(w, r, key)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}
func TestS3VerifiedStorageReadsAndStreams(t *testing.T) {
	ctx := context.Background()
	fixture := &s3Fixture{bucketStatus: 200, objectStatus: 200, deleteStatus: 204}
	server := httptest.NewServer(fixture)
	defer server.Close()
	local, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	sink, err := NewS3(ctx, server.URL, "objects", fixtureS3Credential(), local)
	require.NoError(t, err)
	streamed, empty, absent := BlobNameForTest("streamed"), BlobNameForTest("empty"), BlobNameForTest("absent")
	for name, data := range map[string]string{streamed: "bytes", empty: ""} {
		stage, err := sink.Stage(ctx)
		require.NoError(t, err)
		_, err = io.WriteString(stage, data)
		require.NoError(t, err)
		require.NoError(t, sink.Put(ctx, name, stage))
		require.NoError(t, stage.Discard())
	}
	fixture.mu.Lock()
	require.Equal(t, 1, fixture.multipart)
	require.Equal(t, 1, fixture.completes)
	require.Equal(t, 1, fixture.singles)
	require.ElementsMatch(t, []string{blobKeyForTest(streamed), blobKeyForTest(empty)}, fixture.keys, "each put lands at its name's aa/bb/<name>")
	fixture.objects = map[string][]byte{blobKeyForTest(streamed): []byte("bytes")}
	fixture.mu.Unlock()
	reader, err := sink.Open(ctx, streamed)
	require.NoError(t, err)
	actual, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "bytes", string(actual))
	fixture.mu.Lock()
	fixture.objectStatus = http.StatusForbidden
	fixture.mu.Unlock()
	_, err = sink.Open(ctx, streamed)
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrNotExist, "access denial is not proof that the object is absent")
	fixture.mu.Lock()
	fixture.objectStatus = 404
	fixture.mu.Unlock()
	_, err = sink.Open(ctx, absent)
	require.ErrorIs(t, err, os.ErrNotExist)
	fixture.mu.Lock()
	fixture.bucketStatus = 404
	fixture.mu.Unlock()
	_, err = sink.Open(ctx, absent)
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrNotExist, "gone bucket is not an absent object")
}

// upload counts a single or multipart upload with its SSE request header.
func (s *s3Fixture) upload(w http.ResponseWriter, r *http.Request, key string) {
	switch {
	case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
		s.multipart++
		s.keys = append(s.keys, key)
		s.encryption = append(s.encryption, r.Header.Get("X-Amz-Server-Side-Encryption"))
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>objects</Bucket><Key>opaque/key</Key><UploadId>upload</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") != "":
		s.completes++
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>objects</Bucket><Key>opaque/key</Key><ETag>"complete"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodPut && s.putStatus != 0:
		w.WriteHeader(s.putStatus)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	case r.Method == http.MethodPut:
		if r.URL.Query().Get("partNumber") == "" {
			s.singles++
			s.keys = append(s.keys, key)
			s.encryption = append(s.encryption, r.Header.Get("X-Amz-Server-Side-Encryption"))
		}
		w.Header().Set("ETag", `"part"`)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// list answers a ListObjectsV2 page with every seeded key, or listStatus when a test denies the listing.
func (s *s3Fixture) list(w http.ResponseWriter) {
	if s.listStatus != 0 && s.listStatus != http.StatusOK {
		w.WriteHeader(s.listStatus)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
		return
	}
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var contents strings.Builder
	for _, key := range keys {
		contents.WriteString("<Contents><Key>" + key + "</Key><Size>" + strconv.Itoa(len(s.objects[key])) +
			`</Size><ETag>"object"</ETag><LastModified>2026-11-24T00:00:00.000Z</LastModified></Contents>`)
	}
	_, _ = io.WriteString(w, `<ListBucketResult><Name>objects</Name><Prefix></Prefix><KeyCount>`+strconv.Itoa(len(keys))+
		`</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>`+contents.String()+`</ListBucketResult>`)
}

func (s *s3Fixture) remove(w http.ResponseWriter, r *http.Request, key string) {
	if s.deleteStatus != http.StatusNoContent {
		w.WriteHeader(s.deleteStatus)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
		return
	}
	if !r.URL.Query().Has("uploadId") {
		delete(s.objects, key)
		s.removed = append(s.removed, key)
	}
	w.WriteHeader(s.deleteStatus)
}

func (s *s3Fixture) object(w http.ResponseWriter, key string) ([]byte, bool) {
	data, ok := s.objects[key]
	switch {
	case s.objectStatus != http.StatusOK:
		w.WriteHeader(s.objectStatus)
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	default:
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"object"`)
		return data, true
	}
	return nil, false
}

// TestS3PutKeepsAnIdenticalObjectAndNeverOverwritesADifferentOne: put-if-absent. An object already at the blob's path is
// read back and verified against the content hash: identical bytes are kept without an upload, different bytes fail the
// put and stay as they were.
func TestS3PutKeepsAnIdenticalObjectAndNeverOverwritesADifferentOne(t *testing.T) {
	name := BlobNameForTest("existing")
	for existing, identical := range map[string]bool{"bytes": true, "other": false} {
		t.Run(existing, func(t *testing.T) {
			ctx := t.Context()
			fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent,
				objects: map[string][]byte{blobKeyForTest(name): []byte(existing)}}
			server := httptest.NewServer(fixture)
			t.Cleanup(server.Close)
			sink, _ := fixtureS3Sink(t, server.URL)
			stage, err := sink.Stage(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, stage.Discard()) })
			_, err = io.WriteString(stage, "bytes")
			require.NoError(t, err)
			err = sink.Put(ctx, name, stage)
			if identical {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "differs from the blob")
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			require.Zero(t, fixture.multipart+fixture.singles, "no PutObject is issued over an existing object")
			require.Equal(t, existing, string(fixture.objects[blobKeyForTest(name)]))
		})
	}
}

// TestS3PutRequestsServerSideEncryptionExactlyAsTheCredentialStates: a write target states sse; true asks for SSE-S3 on
// every upload (multipart initiation and single put), false asks for none.
func TestS3PutRequestsServerSideEncryptionExactlyAsTheCredentialStates(t *testing.T) {
	ctx := t.Context()
	local, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	unstated := fixtureS3Credential()
	unstated.SSE = nil
	sink, err := NewS3(ctx, "http://localhost", "objects", unstated, local)
	require.ErrorContains(t, err, "must state sse")
	require.Nil(t, sink)
	sink, err = NewS3(ctx, "http://localhost", "objects", fixtureS3Credential(), nil)
	require.ErrorContains(t, err, "needs a local stage")
	require.Nil(t, sink)
	for sse, header := range map[bool]string{true: "AES256", false: ""} {
		t.Run(strconv.FormatBool(sse), func(t *testing.T) {
			fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent}
			server := httptest.NewServer(fixture)
			t.Cleanup(server.Close)
			credential := fixtureS3Credential()
			credential.SSE = new(sse)
			sink, err := NewS3(ctx, server.URL, "objects", credential, local)
			require.NoError(t, err)
			for _, data := range []string{"bytes", ""} {
				stage, err := sink.Stage(ctx)
				require.NoError(t, err)
				_, err = io.WriteString(stage, data)
				require.NoError(t, err)
				require.NoError(t, sink.Put(ctx, BlobNameForTest(data), stage))
				require.NoError(t, stage.Discard())
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			require.Equal(t, 1, fixture.multipart)
			require.Equal(t, 1, fixture.singles)
			require.Equal(t, []string{header, header}, fixture.encryption)
		})
	}
}

// TestS3WriteProbeProvesTheWriteGrant, for S3 targets: a 0-byte sentinel is
// put under a unique _preflight/ key with the target's SSE option and removed again; a refused put or a refused removal
// fails start-up.
func TestS3WriteProbeProvesTheWriteGrant(t *testing.T) {
	ctx := t.Context()
	local, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	credential := fixtureS3Credential()
	credential.SSE = new(true)
	sink, err := NewS3(ctx, server.URL, "objects", credential, local)
	require.NoError(t, err)
	require.NoError(t, sink.WriteProbe(ctx))
	require.NoError(t, sink.WriteProbe(ctx))
	fixture.mu.Lock()
	require.Len(t, fixture.keys, 2)
	require.NotEqual(t, fixture.keys[0], fixture.keys[1], "every probe has its own key")
	for _, key := range fixture.keys {
		require.True(t, strings.HasPrefix(key, preflightPrefix+"/"), key)
	}
	require.Equal(t, []string{"AES256", "AES256"}, fixture.encryption)
	require.Equal(t, fixture.keys, fixture.removed, "each sentinel is removed")
	fixture.deleteStatus = http.StatusForbidden
	fixture.mu.Unlock()
	require.ErrorContains(t, sink.WriteProbe(ctx), "S3 write probe removal")

	fixture.mu.Lock()
	fixture.putStatus = http.StatusForbidden
	fixture.mu.Unlock()
	require.ErrorContains(t, sink.WriteProbe(ctx), "S3 write probe (credentials, region, bucket, write grant)")
}

// TestS3ObjectErrorsNameBucketAndKey: a failed object read names the bucket and the key.
func TestS3ObjectErrorsNameBucketAndKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusInternalServerError, deleteStatus: http.StatusForbidden}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	sink, err := NewS3(ctx, server.URL, "objects", fixtureS3Credential(), local)
	require.NoError(t, err)
	name := BlobNameForTest("named in errors")
	_, err = sink.Open(ctx, name)
	require.ErrorContains(t, err, "S3 read objects/"+blobKeyForTest(name))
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
