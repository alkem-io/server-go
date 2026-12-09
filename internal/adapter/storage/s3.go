package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// S3 reworks file-replication-service e1f7f37's streaming sink, without its WORM/audit paths.
type S3 struct {
	client  *minio.Client
	bucket  string
	stage   *Local
	options minio.PutObjectOptions
}

// NewS3 opens a write target. Every put requests SSE-S3 exactly when the target's credential says so; a credential that
// does not state it is refused.
func NewS3(ctx context.Context, endpoint, bucket string, credential config.FileStorageCredential, stage *Local) (*S3, error) {
	if credential.SSE == nil {
		return nil, errors.New("S3 storage credentials must state sse")
	}
	if stage == nil {
		return nil, errors.New("S3 storage needs a local stage")
	}
	sink, err := openS3(ctx, endpoint, bucket, credential)
	if err != nil {
		return nil, err
	}
	sink.stage, sink.options = stage, minio.PutObjectOptions{PartSize: 5 << 20}
	if *credential.SSE {
		sink.options.ServerSideEncryption = encrypt.NewSSE()
	}
	return sink, nil
}

// NewS3Source opens a legacy bucket for reading and listing only, with that source's own credentials: the write setting
// does not apply to it (the importer's storage migration).
func NewS3Source(ctx context.Context, endpoint, bucket string, credential config.FileStorageCredential) (*S3, error) {
	return openS3(ctx, endpoint, bucket, credential)
}

func openS3(ctx context.Context, endpoint, bucket string, credential config.FileStorageCredential) (*S3, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin, err := url.Parse(endpoint)
	if err != nil || (origin.Scheme != "https" && origin.Scheme != "http") || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("invalid S3 storage endpoint")
	}
	if credential.AccessKey == "" || credential.SecretKey == "" || credential.Region == "" {
		return nil, errors.New("S3 storage credentials and region are required")
	}
	client, err := newReplicaS3Client(origin, credential)
	if err != nil {
		return nil, err
	}
	sink := &S3{client: client, bucket: bucket}
	if err = sink.Reachable(ctx); err != nil {
		return nil, err
	}
	return sink, nil
}

func newReplicaS3Client(origin *url.URL, credential config.FileStorageCredential) (*minio.Client, error) {
	secure := origin.Scheme == "https"
	transport, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}
	return minio.New(origin.Host, &minio.Options{Creds: credentials.NewStaticV4(credential.AccessKey, credential.SecretKey, ""),
		Secure: secure, Region: credential.Region, Transport: replicaS3Transport{transport}})
}

// MinIO can fill a requested read buffer before returning from Object.Read. Observe the HTTP body underneath it
// so a slow, progressing verification keeps the idle deadline alive.
type replicaS3Transport struct{ http.RoundTripper }

func (t replicaS3Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		request := req.Clone(req.Context())
		request.Body = app.ObserveReplicaStream(req.Context(), req.Body)
		req = request
	}
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil {
		resp.Body = app.ObserveReplicaStream(req.Context(), resp.Body)
	}
	return resp, err
}

func (s *S3) Stage(ctx context.Context) (app.StagedBlob, error) {
	if s.stage == nil {
		return nil, errReadOnlySource
	}
	return s.stage.Stage(ctx)
}

var errReadOnlySource = errors.New("S3 storage source is read-only")

// Put is put-if-absent: an object already at the blob's path is read back and verified against the content hash and is
// never overwritten; a different object fails the put.
func (s *S3) Put(ctx context.Context, name string, stage app.StagedBlob) error {
	if err := ValidateBlobName(name); err != nil {
		return err
	}
	if s.stage == nil {
		return errReadOnlySource
	}
	key := BlobPath(name)
	present, err := s.verifyExisting(ctx, key, stage.Hash(), stage.Size())
	if err != nil || present {
		return err
	}
	reader, err := stage.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	verified := app.NewVerifiedFileReader(app.ObserveReplicaTransfer(ctx, reader), stage.Hash(), stage.Size())
	return s.putStream(ctx, key, verified)
}

func (s *S3) verifyExisting(ctx context.Context, key string, hash [32]byte, size int64) (bool, error) {
	object, err := s.open(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = object.Close() }()
	if _, err := io.Copy(io.Discard, app.NewVerifiedFileReader(object, hash, size)); err != nil {
		return false, fmt.Errorf("an existing object differs from the blob: %w", err)
	}
	return true, nil
}

// Unknown-length upload reaches the integrity reader's EOF before completing multipart.
// The one-byte probe preserves the source's empty-object handling on S3-compatible stores.
func (s *S3) putStream(ctx context.Context, key string, reader io.Reader) error {
	var one [1]byte
	n, err := io.ReadFull(reader, one[:])
	if errors.Is(err, io.EOF) {
		_, err = s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(nil), 0, s.options)
		return s.objectError("put", key, err)
	}
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.bucket, key, io.MultiReader(bytes.NewReader(one[:n]), reader), -1, s.options)
	return s.objectError("put", key, err)
}

// objectError names the bucket and key of a failed object operation; nil stays nil and the cause stays
// matchable.
func (s *S3) objectError(operation, key string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("S3 %s %s/%s: %w", operation, s.bucket, key, err)
}

func (s *S3) Open(ctx context.Context, name string) (app.BlobReader, error) {
	if err := ValidateBlobName(name); err != nil {
		return nil, err
	}
	return s.open(ctx, BlobPath(name))
}

func (s *S3) open(ctx context.Context, key string) (app.BlobReader, error) {
	object, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err == nil {
		_, err = object.Stat()
	}
	if err != nil {
		if object != nil {
			_ = object.Close()
		}
		return nil, s.readError(ctx, key, err)
	}
	return object, nil
}

func (s *S3) readError(ctx context.Context, key string, err error) error {
	response := minio.ToErrorResponse(err)
	if response.StatusCode == http.StatusNotFound || response.Code == "NoSuchKey" {
		if bucketErr := s.Reachable(ctx); bucketErr != nil {
			return bucketErr
		}
		return os.ErrNotExist
	}
	return s.objectError("read", key, err)
}

// Reachable confirms the target bucket answers and exists (startup, readiness, and a NoSuchKey read).
func (s *S3) Reachable(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("S3 storage bucket %s is missing", s.bucket)
	}
	return nil
}

// WriteProbe is file-replication-service e1f7f37 s3 Sink.Preflight with the sentinel removed afterwards (these targets hold no
// object lock): a 0-byte put under a unique _preflight/ key with the target's SSE option proves
// credentials, region, bucket and the write grant, which BucketExists cannot.
func (s *S3) WriteProbe(ctx context.Context) error {
	key := preflightKey()
	if _, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(nil), 0, s.options); err != nil {
		return fmt.Errorf("S3 write probe (credentials, region, bucket, write grant): %w", err)
	}
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("S3 write probe removal: %w", err)
	}
	return nil
}
