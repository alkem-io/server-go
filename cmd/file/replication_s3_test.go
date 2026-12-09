package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestReplicationAcrossFilesystemAndS3 uses the actual PostgreSQL ledger and MinIO adapter. Only the network fault
// is simulated. Once the fault is removed the same signed S3 requests reach MinIO.
func TestReplicationAcrossFilesystemAndS3(t *testing.T) {
	endpoint := os.Getenv("FILE_TEST_MINIO_URL")
	if endpoint == "" {
		t.Skip("requires FILE_TEST_MINIO_URL and isolated MinIO test credentials")
	}
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	sourceRoot, siblingRoot := t.TempDir(), t.TempDir()
	source, err := storage.OpenLocal(ctx, sourceRoot)
	require.NoError(t, err)
	sibling, err := storage.OpenLocal(ctx, siblingRoot)
	require.NoError(t, err)
	staging, _, err := storage.OpenStages(ctx, t.TempDir())
	require.NoError(t, err)
	s3, proxyURL, network := replicaMinIO(t, endpoint, staging)
	const s3Target = "s3-test"
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint,bucket,priority) VALUES
 ('source','fs',$1,NULL,1),('sibling','fs',$2,NULL,2),('s3-test','s3',$3,$4,3)`, sourceRoot, siblingRoot, proxyURL, s3.bucket)
	require.NoError(t, err)

	body := "replica payload " + uuid.NewString()
	blob := plantReplicaSource(t, ctx, pool, source, body)
	counted := &countedReplicaSource{BlobStorage: source}
	targets := map[string]app.BlobStorage{"source": counted, "sibling": sibling, s3Target: s3.target}
	newWorker := func() *app.FileReplicationService {
		worker := app.NewFileReplicationService(store, staging, targets, zap.NewNop())
		worker.TargetStall = 350 * time.Millisecond
		return worker
	}
	worker := newWorker()
	state := func(target string, expected string, attempts int32) {
		t.Helper()
		var gotState string
		var gotAttempts int32
		require.NoError(t, pool.QueryRow(ctx, `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target=$2`,
			blob.Hash[:], target).Scan(&gotState, &gotAttempts))
		require.Equal(t, expected, gotState, target)
		require.Equal(t, attempts, gotAttempts, target)
	}
	makeDue := func() {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE blob_replica SET updated_at=now()-interval '1 day' WHERE target=$1 AND content_hash=$2`, s3Target, blob.Hash[:])
		require.NoError(t, err)
	}
	replicate := func(worker *app.FileReplicationService, want int) {
		t.Helper()
		count, err := worker.Replicate(ctx, 12)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}

	network.mode.Store(replicaUnavailable)
	replicate(worker, 1)
	state("sibling", "present", 1)
	state(s3Target, "failed", 1)
	require.EqualValues(t, 1, counted.opens.Load(), "the two destinations shared the verified source stage")
	stored, err := os.ReadFile(filepath.Join(siblingRoot, storage.BlobPath(blob.Name))) //nolint:gosec // the test's fs target
	require.NoError(t, err)
	require.Equal(t, body, string(stored))

	network.mode.Store(replicaHung)
	makeDue()
	replicate(worker, 0)
	state(s3Target, "failed", 2)
	select {
	case <-network.entered:
	default:
		t.Fatal("the stalled put never reached the S3 endpoint")
	}

	makeDue()
	stopping, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := worker.Replicate(stopping, 12)
		done <- err
	}()
	select {
	case <-network.entered:
		stop()
	case <-time.After(10 * time.Second):
		stop()
		t.Fatal("replication never reached the S3 put before restart")
	}
	require.ErrorIs(t, <-done, context.Canceled)
	state(s3Target, "failed", 3)

	network.mode.Store(replicaHealthy)
	makeDue()
	replicate(newWorker(), 1)
	state(s3Target, "present", 4)
	reader, err := s3.target.Open(ctx, blob.Name)
	require.NoError(t, err)
	stored, readErr := io.ReadAll(reader)
	require.NoError(t, reader.Close())
	require.NoError(t, readErr)
	require.Equal(t, body, string(stored))

	network.mode.Store(replicaSlowVerification)
	_, err = pool.Exec(ctx, `UPDATE blob_replica SET state='failed',updated_at=now()-interval '1 day'
 WHERE target=$1 AND content_hash=$2`, s3Target, blob.Hash[:])
	require.NoError(t, err)
	before := time.Now()
	replicate(newWorker(), 1)
	require.Greater(t, time.Since(before), worker.TargetStall, "an already-durable object may verify for longer than the idle limit while it is progressing")
	state(s3Target, "present", 5)
	network.mode.Store(replicaHealthy)

	laterRoot := t.TempDir()
	later, err := storage.OpenLocal(ctx, laterRoot)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('later','fs',$1)`, laterRoot)
	require.NoError(t, err)
	targets["later"] = later
	seedCoolingReplicaBacklog(t, ctx, pool)
	cooling := newWorker()
	for range 5 {
		cooling.Circuit.Record(s3Target, false)
	}
	replicate(cooling, 1)
	state("later", "present", 1)
	var skipped int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM blob_replica WHERE target=$1 AND state='pending' AND attempts=0`, s3Target).Scan(&skipped))
	require.Equal(t, 1000, skipped, "a full oldest batch for the cooling target consumed no attempts")
	probes, err := store.ReplicaCandidates(ctx, app.ReplicaSelection{Limit: 12, Probes: []string{s3Target}})
	require.NoError(t, err)
	require.Len(t, probes, 1, "a half-open target contributes a single candidate despite its backlog")
}

func seedCoolingReplicaBacklog(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(ctx, `WITH old_blobs AS (
 INSERT INTO blob(content_hash,name,size,committed)
 SELECT sha256(convert_to('cooling backlog '||n,'UTF8')),encode(sha256(convert_to('name '||n,'UTF8')),'hex'),1,true
 FROM generate_series(1,1000) n RETURNING content_hash
)
INSERT INTO blob_replica(content_hash,target,state,updated_at)
SELECT b.content_hash,t.name,CASE WHEN t.name='s3-test' THEN 'pending' ELSE 'present' END,now()-interval '1 day'
FROM old_blobs b CROSS JOIN storage_target t WHERE t.enabled`)
	require.NoError(t, err)
}

// TestReplicationRestartsAfterProcessExit interrupts the actual server after StartBlobReplicaPut committed.
func TestReplicationRestartsAfterProcessExit(t *testing.T) {
	endpoint := os.Getenv("FILE_TEST_MINIO_URL")
	if endpoint == "" {
		t.Skip("requires FILE_TEST_MINIO_URL and isolated MinIO test credentials")
	}
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	t.Setenv("FILE_REPLICA_INTERVAL", "20ms")
	port := fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	staging, _, err := storage.OpenStages(t.Context(), t.TempDir())
	require.NoError(t, err)
	s3, proxyURL, network := replicaMinIO(t, endpoint, staging)

	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,bucket,priority) VALUES('second','s3',$1,$2,105)`, proxyURL, s3.bucket)
	require.NoError(t, err)
	credentials, err := json.Marshal(map[string]any{"second": map[string]any{
		"access_key": os.Getenv("FILE_TEST_MINIO_ACCESS"), "secret_key": os.Getenv("FILE_TEST_MINIO_SECRET"), "region": "us-east-1", "sse": false,
	}})
	require.NoError(t, err)
	t.Setenv("FILE_STORAGE_CREDENTIALS", string(credentials))

	base := "http://127.0.0.1:" + port
	first := startReplicaProcess(t, base)
	network.mode.Store(replicaHung)
	content := []byte("%PDF-1.4\n% crash witness " + uuid.NewString() + "\n%%EOF\n")
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	token, err := (&app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}).
		Request(actor, attachmentUploadRequest(owner, "application/pdf", int64(len(content))))
	require.NoError(t, err)
	created := putFile(t, base+token.URL, token.Token, "application/pdf", content)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	select {
	case <-network.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the running file service never began its S3 put")
	}
	require.NoError(t, first.command.Process.Kill())
	<-first.done

	hash := sha256.Sum256(content)
	var attempt int
	var state, name string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT r.attempts,r.state,b.name FROM blob_replica r JOIN blob b USING(content_hash)
 WHERE r.target='second' AND r.content_hash=$1`, hash[:]).Scan(&attempt, &state, &name))
	require.Equal(t, 1, attempt)
	require.Equal(t, "pending", state)
	_, err = pool.Exec(t.Context(), `UPDATE blob_replica SET updated_at=now()-interval '1 day' WHERE target='second' AND content_hash=$1`, hash[:])
	require.NoError(t, err)
	network.mode.Store(replicaHealthy)
	startReplicaProcess(t, base)
	require.Eventually(t, func() bool {
		err := pool.QueryRow(t.Context(), `SELECT attempts,state FROM blob_replica WHERE target='second' AND content_hash=$1`, hash[:]).Scan(&attempt, &state)
		return err == nil && attempt == 2 && state == "present"
	}, 10*time.Second, 20*time.Millisecond)
	reader, err := s3.target.Open(t.Context(), name)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, content, data)
}

type replicaProcess struct {
	command *exec.Cmd
	done    chan struct{}
}

func startReplicaProcess(t *testing.T, base string) replicaProcess {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunReplicaProcess$") //nolint:gosec // this test binary
	command.Env = append(os.Environ(), "FILE_TEST_RUN_REPLICA_PROCESS=1")
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	require.NoError(t, command.Start())
	done := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = command.Process.Kill()
			<-done
		}
	})
	require.Eventually(t, func() bool { return get(base+"/live") == http.StatusOK }, 10*time.Second, 20*time.Millisecond)
	return replicaProcess{command: command, done: done}
}

func TestRunReplicaProcess(t *testing.T) {
	if os.Getenv("FILE_TEST_RUN_REPLICA_PROCESS") == "1" {
		require.Equal(t, 0, realMain(t.Context()))
	}
}

func plantReplicaSource(t *testing.T, ctx context.Context, pool *pgxpool.Pool, source app.BlobStorage, body string) app.Blob {
	t.Helper()
	stage, err := source.Stage(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, stage.Discard()) }()
	_, err = io.WriteString(stage, body)
	require.NoError(t, err)
	blob := app.Blob{Name: stage.Name(), Hash: sha256.Sum256([]byte(body)), Size: int64(len(body))}
	require.NoError(t, source.Put(ctx, blob.Name, stage))
	_, err = pool.Exec(ctx, `WITH new_blob AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash
) INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'source','present' FROM new_blob`, blob.Hash[:], blob.Name, blob.Size)
	require.NoError(t, err)
	return blob
}

type countedReplicaSource struct {
	app.BlobStorage
	opens atomic.Int64
}

func (s *countedReplicaSource) Open(ctx context.Context, name string) (app.BlobReader, error) {
	s.opens.Add(1)
	return s.BlobStorage.Open(ctx, name)
}

const (
	replicaHealthy = iota
	replicaUnavailable
	replicaHung
	replicaSlowVerification
)

type replicaNetwork struct {
	mode    atomic.Int32
	entered chan struct{}
}

type replicaS3 struct {
	target *storage.S3
	bucket string
}

func replicaMinIO(t *testing.T, endpoint string, staging *storage.Local) (replicaS3, string, *replicaNetwork) {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	require.NoError(t, err)
	access, secret := os.Getenv("FILE_TEST_MINIO_ACCESS"), os.Getenv("FILE_TEST_MINIO_SECRET")
	client, err := minio.New(upstream.Host, &minio.Options{Region: "us-east-1", Secure: upstream.Scheme == "https",
		Creds: credentials.NewStaticV4(access, secret, "")})
	require.NoError(t, err)
	bucket := "repl-" + uuid.NewString()
	require.NoError(t, client.MakeBucket(t.Context(), bucket, minio.MakeBucketOptions{}))
	proxy := httputil.NewSingleHostReverseProxy(upstream) //nolint:gosec // isolated MinIO test endpoint
	network := &replicaNetwork{entered: make(chan struct{}, 4)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// HEAD used by the adapter's idempotence check still reaches MinIO.
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/"+bucket+"/") && r.URL.Query().Has("uploads") {
			switch network.mode.Load() {
			case replicaUnavailable:
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "<Error><Code>ServiceUnavailable</Code><Message>S3 target unavailable</Message></Error>")
				return
			case replicaHung:
				select {
				case network.entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/"+bucket+"/") && network.mode.Load() == replicaSlowVerification {
			w = slowReplicaResponse{ResponseWriter: w, done: r.Context().Done()}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	sse := false
	target, err := storage.NewS3(t.Context(), server.URL, bucket, config.FileStorageCredential{
		AccessKey: access, SecretKey: secret, Region: "us-east-1", SSE: &sse,
	}, staging)
	require.NoError(t, err)
	return replicaS3{target: target, bucket: bucket}, server.URL, network
}

type slowReplicaResponse struct {
	http.ResponseWriter
	done <-chan struct{}
}

func (w slowReplicaResponse) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n, err := w.ResponseWriter.Write(p[:min(len(p), 8)])
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
		if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
			return written, err
		}
		select {
		case <-time.After(90 * time.Millisecond):
		case <-w.done:
			return written, context.Canceled
		}
	}
	return written, nil
}
