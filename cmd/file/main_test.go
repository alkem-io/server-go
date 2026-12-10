package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

type fakeTargets struct {
	rows []app.FileStorageTarget
	err  error
}

func (f fakeTargets) FileStorageTargets(context.Context) ([]app.FileStorageTarget, error) {
	return f.rows, f.err
}

func TestStorageTargetsOpensEveryEnabledTargetAndRefusesBadRows(t *testing.T) {
	ctx := t.Context()
	readOnly := t.TempDir()
	require.NoError(t, os.Chmod(readOnly, 0o500))       //nolint:gosec // a mounted read-only volume
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) }) //nolint:gosec // restored for TempDir removal
	t.Setenv("FILE_STORAGE_CREDENTIALS", `{"remote":{"access_key":"a","secret_key":"s","region":"r"},"regionless":{"access_key":"a","secret_key":"s"}}`)
	targets, err := storageTargets(ctx, fakeTargets{rows: []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: t.TempDir()}}}, testStaging(t), nil)
	require.NoError(t, err)
	require.Contains(t, targets, "local")

	for name, tc := range map[string]struct {
		lister fakeTargets
		want   string
	}{
		"listing fails":       {fakeTargets{err: errors.New("ledger down")}, "ledger down"},
		"none enabled":        {fakeTargets{}, "no enabled storage target"},
		"relative fs path":    {fakeTargets{rows: []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: "relative"}}}, "absolute filesystem endpoint"},
		"missing fs root":     {fakeTargets{rows: []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: filepath.Join(t.TempDir(), "unmounted")}}}, "storage target local: storage directory"},
		"read-only fs root":   {fakeTargets{rows: []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: readOnly}}}, "storage target local: storage directory " + readOnly + " is not writable"},
		"s3 without entry":    {fakeTargets{rows: []app.FileStorageTarget{{Name: "other", Kind: "s3", Endpoint: "https://s3.example", Bucket: "b"}}}, "missing FILE_STORAGE_CREDENTIALS entry"},
		"s3 invalid endpoint": {fakeTargets{rows: []app.FileStorageTarget{{Name: "remote", Kind: "s3", Endpoint: "ftp://s3.example", Bucket: "b"}}}, "storage target remote"},
		"unknown adapter":     {fakeTargets{rows: []app.FileStorageTarget{{Name: "odd", Kind: "tape"}}}, "storage target odd has unknown kind tape (want fs|s3)"},
		"s3 without bucket":   {fakeTargets{rows: []app.FileStorageTarget{{Name: "remote", Kind: "s3", Endpoint: "https://s3.example"}}}, "storage target remote (s3) requires endpoint and bucket"},
		"s3 without region":   {fakeTargets{rows: []app.FileStorageTarget{{Name: "regionless", Kind: "s3", Endpoint: "https://s3.example", Bucket: "b"}}}, "storage target regionless (s3) credentials require access_key, secret_key and region"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := storageTargets(ctx, tc.lister, testStaging(t), nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestStorageTargetsRefusesUnreadableCredentials(t *testing.T) {
	t.Setenv("FILE_STORAGE_CREDENTIALS", `not json`)
	_, err := storageTargets(t.Context(), fakeTargets{rows: []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: t.TempDir()}}}, testStaging(t), nil)
	require.Error(t, err)
}

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func TestRouterAnswersLivenessReadinessAndMalformedIDs(t *testing.T) {
	ctx := t.Context()
	present, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	gone := t.TempDir()
	vanished, err := storage.NewLocal(ctx, gone)
	require.NoError(t, err)
	require.NoError(t, os.Remove(gone))
	targets := map[string]app.BlobStorage{"local": present}
	healthy := router(fakePinger{}, targets, &app.FileDownloadService{}, &uploadHandler{}, nil, zap.NewNop())
	require.Equal(t, http.StatusOK, status(t, healthy, "/live"))
	require.Equal(t, http.StatusOK, status(t, healthy, "/health"))
	require.Equal(t, http.StatusNotFound, status(t, healthy, "/api/files/not-a-uuid"), "a malformed id is answered without a verdict")
	require.Equal(t, http.StatusNotFound, status(t, healthy, "/internal/authz/file"), "the public port serves no internal route")
	for name, unready := range map[string]http.Handler{
		"database down":        router(fakePinger{err: errors.New("down")}, targets, &app.FileDownloadService{}, &uploadHandler{}, nil, zap.NewNop()),
		"target unreachable":   router(fakePinger{}, map[string]app.BlobStorage{"local": present, "gone": vanished}, &app.FileDownloadService{}, &uploadHandler{}, nil, zap.NewNop()),
		"target without probe": router(fakePinger{}, map[string]app.BlobStorage{"opaque": opaqueTarget{}}, &app.FileDownloadService{}, &uploadHandler{}, nil, zap.NewNop()),
	} {
		require.Equal(t, http.StatusServiceUnavailable, status(t, unready, "/health"), name)
	}
}

type opaqueTarget struct{ app.BlobStorage }

type countingReconciler struct{ calls atomic.Int32 }

func (c *countingReconciler) Reconcile(context.Context) error {
	c.calls.Add(1)
	return errors.New("ledger unavailable")
}

func TestReconcileCacheRunsOnItsCadenceAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cache := &countingReconciler{}
	done := make(chan struct{})
	go func() { reconcileCache(ctx, uuid.New(), cache, time.Millisecond, zap.NewNop()); close(done) }()
	require.Eventually(t, func() bool { return cache.calls.Load() >= 2 }, 3*time.Second, time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reconciliation did not stop")
	}
}

func TestServeReportsABusyPortAndStopsOnCancel(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = busy.Close() }()
	require.Error(t, serve(t.Context(), &http.Server{Addr: busy.Addr().String(), ReadHeaderTimeout: time.Second}, zap.NewNop()))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, serve(ctx, &http.Server{Addr: reserveAddress(t), ReadHeaderTimeout: time.Second}, zap.NewNop()))
}

// TestRunServesThroughCoreVerdict starts the binary against a real database: a file request is answered
// only after core's verdict, and a refusal is the masked 403.
// TestRunServesThroughCoreVerdict is the file binary's half of the witness; core's half, the real Auth chain
// and file verdict, is cmd/core TestCoreStartupAndSpacesWithRestrictedRuntime. Imported rows and bytes on an fs target.
func TestRunServesThroughCoreVerdict(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	storageRoot := t.TempDir()
	content := []byte("cut 1 serves existing files")
	hash := sha256.Sum256(content)
	// A blob is read at aa/bb/<its name>; an imported name is the legacy SHA3, never the content hash.
	legacyName, absentName := sha3.Sum256(content), sha3.Sum256([]byte("an object no target holds"))
	name, absent := hex.EncodeToString(legacyName[:]), hex.EncodeToString(absentName[:])
	require.NoError(t, os.MkdirAll(filepath.Join(storageRoot, name[0:2], name[2:4]), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(storageRoot, name[0:2], name[2:4], name), content, 0o600))
	missing := sha256.Sum256([]byte("an object no target holds"))
	var stored, lost uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO storage_target(name,kind,endpoint) VALUES('fil1a','fs','`+storageRoot+`')`); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$3,$2,true),($4,$5,1,true) RETURNING content_hash,size),
 r AS (INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'fil1a','present' FROM b),
 f AS (INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT entity_bucket(platform_id()),content_hash,'text/plain',size,'witness','{"format":"text/plain","format_version":1}',
 '00000000-0000-0000-0000-00000000000b','attached' FROM b RETURNING id,content_hash)
 SELECT (SELECT id FROM f WHERE content_hash=$1),(SELECT id FROM f WHERE content_hash=$4)`,
			hash[:], len(content), name, missing[:], absent).Scan(&stored, &lost)
	}))
	var asked atomic.Int32
	var denyAll atomic.Bool
	core := startCore(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var check app.FileAuthzCheckRequest
		_ = json.NewDecoder(r.Body).Decode(&check)
		id := check.File.String()
		if r.URL.Path == "/internal/authz/file" && !denyAll.Load() && (id == stored.String() || id == lost.String()) {
			_, _ = w.Write([]byte(`{"allowed":true}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"FORBIDDEN"}`))
	}))
	port := reserveAddress(t)
	_, portNumber, err := net.SplitHostPort(port)
	require.NoError(t, err)
	databaseURL, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	databaseURL.Path = "/" + pool.Config().ConnConfig.Database
	t.Setenv("DATABASE_URL", databaseURL.String())
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://"+core)
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	t.Setenv("FILE_PORT", portNumber)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	fileEnv(t)

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- run(ctx, zap.NewNop()) }()
	base := "http://127.0.0.1:" + portNumber
	require.Eventually(t, func() bool {
		select {
		case err := <-result:
			t.Fatalf("file server stopped during startup: %v", err)
		default:
		}
		return get(base+"/live") == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, http.StatusOK, get(base+"/health"))

	for range 2 {
		before := asked.Load()
		code, header, body := fetch(t, base+"/api/files/"+stored.String())
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, content, body)
		require.Equal(t, `"`+hex.EncodeToString(hash[:])+`"`, header.Get("ETag"))
		require.Equal(t, "private, no-cache", header.Get("Cache-Control"))
		require.Equal(t, before+1, asked.Load(), "every request asks core afresh")
	}
	require.Equal(t, http.StatusNotFound, get(base+"/api/files/"+lost.String()), "an authorized file whose object no target holds")
	require.Equal(t, http.StatusForbidden, get(base+"/api/files/"+uuid.NewString()), "a denied or absent file is the one masked verdict")
	before := asked.Load()
	require.Equal(t, http.StatusNotFound, get(base+"/api/files/not-a-uuid"))
	require.Equal(t, http.StatusNotFound, get(base+"/internal/authz/file"), "the file container serves no internal route")
	require.Equal(t, before, asked.Load(), "a malformed id asks for no verdict")
	denyAll.Store(true)
	require.Equal(t, http.StatusForbidden, get(base+"/api/files/"+stored.String()), "cached bytes are refused once the verdict denies")
	cancel()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("file server did not stop")
	}
}

func fetch(t *testing.T, url string) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String()) // Traefik's forward for an anonymous browser
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header, body
}

func TestRunRefusesInvalidStartup(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "DATABASE_URL is required")

	t.Setenv("DATABASE_URL", "postgres://%zz")
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	fileEnv(t)
	t.Setenv("CORE_INTERNAL_URL", "http://core:8443")
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	require.Error(t, run(t.Context(), zap.NewNop()), "an unparsable database URL")

	t.Setenv("DATABASE_URL", "postgres://u:p@"+freeAddress(t)+"/db?connect_timeout=1")
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "database")
}

func status(t *testing.T, handler http.Handler, path string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return recorder.Code
}

func get(url string) int {
	request, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx // test probe
	if err != nil {
		return 0
	}
	request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		return 0
	}
	defer func() { _ = response.Body.Close() }()
	return response.StatusCode
}

// freeAddress returns a loopback address nothing in this process listens on: a database nobody serves, or a port another
// process binds. The port comes from below the ephemeral range (32768+ on Linux, 49152+ on macOS and Windows): a port the
// kernel hands out for ":0" is also the pool of outgoing connections' source ports, so one of the test's own database
// connections could take it between this check and the other process's bind ("address already in use"). A server this
// process starts takes reserveAddress instead.
func freeAddress(t *testing.T) string {
	t.Helper()
	for range 100 {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(20000+rand.IntN(12768)))) //nolint:gosec // a test port, not a secret
		if err != nil {
			continue
		}
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		return address
	}
	t.Fatal("no free port below the ephemeral range")
	return ""
}

// reserved holds the listeners tests bound ahead of the file server, by port. listen hands each one to the server that
// asks for its port, so nothing else can take the port between the test's choice and the server's start.
var reserved sync.Map

func init() {
	bind := listen
	listen = func(address string) (net.Listener, error) {
		if _, port, err := net.SplitHostPort(address); err == nil {
			if listener, ok := reserved.LoadAndDelete(port); ok {
				return listener.(net.Listener), nil
			}
		}
		return bind(address)
	}
}

// reserveAddress binds a loopback listener on a kernel-chosen port and holds it until the file server under test takes
// it over through listen, as startCore owns its listener; the test's cleanup closes one no server took.
func reserveAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	reserved.Store(port, listener)
	t.Cleanup(func() { releaseAddress(address) })
	return address
}

// releaseAddress closes a reserved listener no server in this process took, for a file binary started as its own process.
func releaseAddress(address string) {
	if _, port, err := net.SplitHostPort(address); err == nil {
		if listener, ok := reserved.LoadAndDelete(port); ok {
			_ = listener.(net.Listener).Close()
		}
	}
}

// startCore serves the core internal routes over plain h2c, as the in-cluster listener does.
func startCore(t *testing.T, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler, Protocols: protocols, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return fmt.Sprintf("127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port)
}

// TestRunRefusesAnUnusableDeployment: each startup prerequisite of the file container stops it with a named error.
func TestRunRefusesAnUnusableDeployment(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	databaseURL, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	databaseURL.Path = "/" + pool.Config().ConnConfig.Database
	t.Setenv("DATABASE_URL", databaseURL.String())
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://127.0.0.1:1")
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	fileEnv(t)
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "no enabled storage target")

	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('fil1a','fs',$1)`, t.TempDir())
	require.NoError(t, err)
	blocked := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(blocked, "cache"), nil, 0o600))
	t.Setenv("FILE_CACHE_DIR", blocked)
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "file cache")

	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("CORE_INTERNAL_URL", "https://core:8443")
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "core internal origin")

	t.Setenv("CORE_INTERNAL_URL", "http://127.0.0.1:1")
	t.Setenv("IMAGE_PIXEL_BUDGET", "0")
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "IMAGE_PIXEL_BUDGET")
	t.Setenv("IMAGE_PIXEL_BUDGET", "100000000")
	cache := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cache, "stage"), nil, 0o600))
	t.Setenv("FILE_CACHE_DIR", cache)
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "upload staging")

	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = busy.Close() }()
	t.Setenv("FILE_INTERNAL_ADDRESS", busy.Addr().String())
	_, port, err := net.SplitHostPort(reserveAddress(t))
	require.NoError(t, err)
	t.Setenv("FILE_PORT", port)
	require.ErrorContains(t, run(t.Context(), zap.NewNop()), "address already in use", "a busy internal listener stops the container")
}

func TestRealMainReportsFailure(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	require.Equal(t, 1, realMain(context.Background()))
}

// TestRealMainServesUntilTerminated runs the binary's entry until SIGTERM, the deployment's stop signal.
func TestRealMainServesUntilTerminated(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('fil1a','fs',$1)`, t.TempDir())
	require.NoError(t, err)
	databaseURL, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	databaseURL.Path = "/" + pool.Config().ConnConfig.Database
	_, portNumber, err := net.SplitHostPort(reserveAddress(t))
	require.NoError(t, err)
	t.Setenv("DATABASE_URL", databaseURL.String())
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://127.0.0.1:1")
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	t.Setenv("FILE_PORT", portNumber)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	fileEnv(t)
	code := make(chan int, 1)
	go func() { code <- realMain(context.Background()) }()
	require.Eventually(t, func() bool { return get("http://127.0.0.1:"+portNumber+"/live") == http.StatusOK }, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	select {
	case got := <-code:
		require.Zero(t, got)
	case <-time.After(10 * time.Second):
		t.Fatal("file server did not stop on SIGTERM")
	}
}

// TestWithNoTrustSettingTheFileContainerServesFilesAndNoTrustRoute is the no-signer witness on cmd/file's side,
// in either build: an upload and its download work, and the gateway's routes are not there.
func TestWithNoTrustSettingTheFileContainerServesFilesAndNoTrustRoute(t *testing.T) {
	witnessNoSigner(t, nil)
}

// witnessNoSigner starts the file container with the given trust settings, proves it serves files and has no trust route, and
// returns its logs.
func witnessNoSigner(t *testing.T, settings map[string]string) *bytes.Buffer {
	t.Helper()
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	for key, value := range settings {
		t.Setenv(key, value)
	}
	var logs bytes.Buffer
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.Lock(zapcore.AddSync(&logs)), zap.DebugLevel))
	public := serveFileTestContainerLogged(t, fileContainerEnv(t, pool, t.TempDir(), t.TempDir()), logger)
	internal := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	call := func(method, path, mime string, body io.Reader) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, path, body) //nolint:gosec // test listeners
		require.NoError(t, err)
		req.Header.Set("Content-Type", mime)
		client := http.DefaultClient
		if strings.HasPrefix(path, internal) {
			client = h2cClient()
		}
		resp, err := client.Do(req) //nolint:gosec // test listeners
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	const payload = "%PDF-1.4\n% no signer\n%%EOF\n"
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	head := make(textproto.MIMEHeader)
	head.Set("Content-Disposition", `form-data; name="file"; filename="x.pdf"`)
	head.Set("Content-Type", "application/pdf")
	part, err := form.CreatePart(head)
	require.NoError(t, err)
	_, err = io.WriteString(part, payload)
	require.NoError(t, err)
	require.NoError(t, form.WriteField("displayName", "x.pdf"))
	require.NoError(t, form.WriteField("storageBucketId", owner.String()))
	require.NoError(t, form.Close())
	status, data := call(http.MethodPost, internal+"/internal/file", form.FormDataContentType(), &body)
	require.Equal(t, http.StatusCreated, status, string(data))
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	require.NoError(t, json.Unmarshal(data, &created))
	status, data = call(http.MethodGet, internal+"/internal/file/"+created.ID.String()+"/content", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, payload, string(data), "the upload downloads")
	status, _ = call(http.MethodGet, internal+"/v1/sign/status?correlationId=x", "", nil)
	require.Equal(t, http.StatusNotFound, status, "no gateway route on the internal listener")
	status, _ = call(http.MethodPost, internal+"/internal/file/"+created.ID.String()+"/verification", "", nil)
	require.Equal(t, http.StatusServiceUnavailable, status, "no signer")
	status, _ = call(http.MethodGet, public+"/oauth/cleverbase/callback?state=x", "", nil)
	require.Equal(t, http.StatusNotFound, status, "no provider callback on the public listener")
	return &logs
}

// malformedTrustYAML points cmd/file at an alkemio.yml whose trust_gateway_session_ttl, set nowhere else, is a mapping:
// the one invariant, exercised in both builds.
func malformedTrustYAML(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte("file:\n  trust_gateway_session_ttl: {not: scalar}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	t.Setenv("TRUST_GATEWAY_SESSION_TTL", "")
	require.NoError(t, os.Unsetenv("TRUST_GATEWAY_SESSION_TTL"))
}
