package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// fileEnv gives the file container its upload verification key, that of a fresh signer as core's UPLOAD_KEY_ID pair, and a
// free internal listener address.
func fileEnv(t *testing.T) *httpadapter.UploadTokenCodec {
	t.Helper()
	t.Setenv("FILE_INTERNAL_ADDRESS", freeAddress(t))
	t.Setenv("FILE_REPLICA_INTERVAL", "10s")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	encoded, err := json.Marshal(map[string]string{"upload-test": base64.StdEncoding.EncodeToString(public)})
	require.NoError(t, err)
	t.Setenv("UPLOAD_PUBLIC_KEYS", string(encoded))
	signer, err := httpadapter.NewUploadTokenSigner("upload-test", private)
	require.NoError(t, err)
	return signer
}

func attachmentUploadRequest(owner uuid.UUID, mime string, size int64) app.UploadRequest {
	return app.UploadRequest{Owner: owner, MIME: mime, Size: size, Action: app.UploadCreateAndAttach,
		Destination: &app.UploadDestination{Slot: "attachment"}}
}

func uploadingUser(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	var user uuid.UUID
	name := "uploader-" + uuid.NewString()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Up','Loader','Up Loader')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&user)
	}))
	return user
}

type uploadReply struct {
	status int
	body   map[string]any
}

func putFile(t *testing.T, target, token, mime string, content []byte) uploadReply {
	t.Helper()
	return putNamedFile(t, target, token, mime, `attachment; filename="report.pdf"`, content)
}

func putNamedFile(t *testing.T, target, token, mime, disposition string, content []byte) uploadReply {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, target, bytes.NewReader(content))
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Content-Type", mime)
	if disposition != "" {
		request.Header.Set("Content-Disposition", disposition)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	reply := uploadReply{status: response.StatusCode}
	require.NoError(t, json.Unmarshal(raw, &reply.body), string(raw))
	return reply
}

// TestUploadNameDecodesTheClientsFilename covers the filename* that encodeURIComponent builds, with the characters it leaves
// raw, and the plain form; an undecodable or unstorable name is refused.
func TestUploadNameDecodesTheClientsFilename(t *testing.T) {
	for disposition, want := range map[string]string{
		`attachment; filename*=UTF-8''image%20(1).png`:                                    "image (1).png",
		`attachment; filename*=UTF-8''a!~*'()b.png`:                                       "a!~*'()b.png",
		`attachment; filename*=utf-8'de'M%C3%BCller%20%D0%BE%D1%82%D1%87%D1%91%D1%82.pdf`: "Müller отчёт.pdf",
		`attachment; filename="image (1).png"`:                                            "image (1).png",
		`attachment; filename=report.pdf`:                                                 "report.pdf",
		`attachment; filename="fallback.png"; filename*=UTF-8''real%20(2).png`:            "real (2).png",
		`attachment; filename*=UTF-8''real.png; filename="fallback.png"`:                  "real.png",
		`attachment; Filename* = UTF-8''image%20(1).png`:                                  "image (1).png",
		`attachment; filename="notes; filename*=draft \"1\".txt"`:                         `notes; filename*=draft "1".txt`,
		`attachment`: "",
		"":           "",
	} {
		name, err := uploadName(disposition)
		require.NoError(t, err, disposition)
		require.Equal(t, want, name, disposition)
	}
	for _, disposition := range []string{
		`attachment; filename*=UTF-8''%ZZ.png`,
		`attachment; FILENAME*=UTF-8''%ZZ.png`,
		`attachment; filename*=UTF-8''%FF.png`,
		`attachment; filename*=UTF-8''a%00b.png`,
		`attachment; filename*=ISO-8859-1''a.png`,
		`attachment; filename*=`,
		`attachment; filename=`,
	} {
		_, err := uploadName(disposition)
		require.Error(t, err, disposition)
	}
}

// TestUploadStoresTheTicketFileOnce runs core's requestUpload against the shared database, then the browser's PUT through
// the running file container: the bytes land on a storage target at aa/bb/<blob name>, a retry answers the same file, and an unfinished
// request leaves no file row.
func TestUploadStoresTheTicketFileOnce(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	storageRoot := t.TempDir()
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('upload','fs',$1)`, storageRoot)
	require.NoError(t, err)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	content := []byte("%PDF-1.4\n% upload witness " + uuid.NewString() + "\n%%EOF\n")
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}
	requested, err := uploads.Request(actor, attachmentUploadRequest(owner, "application/pdf", int64(len(content))))
	require.NoError(t, err)
	claims, err := signer.VerifyUpload(t.Context(), requested.Token, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 7, claims.FileID.Version())
	var rowCount int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, claims.FileID).Scan(&rowCount))
	require.Zero(t, rowCount, "ticket issuance writes no file row")

	core := startCore(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	_, port, err := net.SplitHostPort(freeAddress(t))
	require.NoError(t, err)
	databaseURL, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	databaseURL.Path = "/" + pool.Config().ConnConfig.Database
	t.Setenv("DATABASE_URL", databaseURL.String())
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://"+core)
	cacheDir := t.TempDir()
	t.Setenv("FILE_CACHE_DIR", cacheDir)
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	t.Setenv("FILE_PORT", port)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- run(ctx, zap.NewNop()) }()
	base := "http://127.0.0.1:" + port
	require.Eventually(t, func() bool { return get(base+"/live") == http.StatusOK }, 10*time.Second, 20*time.Millisecond)
	target := base + requested.URL

	created := putFile(t, target, requested.Token, "application/pdf", content)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	require.Equal(t, claims.FileID.String(), created.body["id"])
	require.Equal(t, "application/pdf", created.body["mime"])
	require.EqualValues(t, len(content), created.body["size"])
	require.Equal(t, false, created.body["reused"])
	hash := sha256.Sum256(content)
	var name string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT name FROM blob WHERE content_hash=$1`, hash[:]).Scan(&name))
	stored, err := os.ReadFile(filepath.Join(storageRoot, storage.BlobPath(name))) //nolint:gosec // the test's own storage root
	require.NoError(t, err)
	require.Equal(t, content, stored)

	stageDir := filepath.Join(cacheDir, "stage")
	unavailableStage := filepath.Join(cacheDir, "stage-disabled")
	require.NoError(t, os.Rename(stageDir, unavailableStage))
	retried := putFile(t, target, requested.Token, "application/pdf", content)
	require.Equal(t, http.StatusOK, retried.status)
	require.Equal(t, created.body["id"], retried.body["id"])
	require.Equal(t, true, retried.body["reused"])

	changed := putNamedFile(t, target, requested.Token, "application/pdf", `attachment; filename="other.pdf"`,
		append(append([]byte(nil), content...), '\n'))
	require.Equal(t, http.StatusOK, changed.status)
	require.Equal(t, retried.body, changed.body)

	code, _, downloaded := fetch(t, base+"/api/files/"+created.body["id"].(string))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, content, downloaded)

	second, err := uploads.Request(actor, attachmentUploadRequest(owner, "application/pdf", int64(len(content))))
	require.NoError(t, err)
	secondClaims, err := signer.VerifyUpload(t.Context(), second.Token, time.Now())
	require.NoError(t, err)
	require.NotEqual(t, claims.FileID, secondClaims.FileID)
	require.Equal(t, http.StatusInternalServerError, putFile(t, target, second.Token, "application/pdf", content).status,
		"a fresh upload cannot stage while the directory is absent")
	require.NoError(t, os.Rename(unavailableStage, stageDir))
	abortStartedUpload(t, target, second.Token)

	for label, refused := range map[string]struct {
		target, token, mime string
		body                []byte
		status              int
	}{
		"no token":           {target, "", "application/pdf", content, http.StatusUnauthorized},
		"forged token":       {target, requested.Token + "x", "application/pdf", content, http.StatusUnauthorized},
		"another bucket":     {base + "/api/storage/" + uuid.NewString() + "/files", requested.Token, "application/pdf", content, http.StatusForbidden},
		"undeclared type":    {target, second.Token, "text/plain", content, http.StatusUnsupportedMediaType},
		"over the token max": {target, requested.Token, "application/pdf", make([]byte, requested.MaxSize+1), http.StatusRequestEntityTooLarge},
	} {
		reply := putFile(t, refused.target, refused.token, refused.mime, refused.body)
		require.Equal(t, refused.status, reply.status, label)
	}
	for label, refused := range map[string]struct {
		target, disposition string
		status              int
	}{
		"a malformed bucket":         {base + "/api/storage/not-a-uuid/files", `attachment; filename="report.pdf"`, http.StatusNotFound},
		"a malformed disposition":    {target, `attachment; filename=`, http.StatusBadRequest},
		"a name no column can store": {target, `attachment; filename*=UTF-8''a%00b.pdf`, http.StatusBadRequest},
	} {
		reply := putNamedFile(t, refused.target, requested.Token, "application/pdf", refused.disposition, content)
		require.Equal(t, refused.status, reply.status, label)
	}
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1`, owner).Scan(&rows))
	require.Equal(t, 1, rows, "refusals and retries add no file row")
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, secondClaims.FileID).Scan(&rows))
	require.Zero(t, rows, "an unfinished upload leaves no file row")
	var used int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT sum(size) FROM file WHERE bucket_id=$1`, owner).Scan(&used))
	require.EqualValues(t, len(content), used, "the repeated ticket charges quota once")
	independent := putNamedFile(t, target, second.Token, "application/pdf", `attachment; filename*=UTF-8''image%20(1).png`, content)
	require.Equal(t, http.StatusCreated, independent.status, independent.body)
	require.Equal(t, secondClaims.FileID.String(), independent.body["id"])
	var storedName string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT name FROM file WHERE id=$1`, secondClaims.FileID).Scan(&storedName))
	require.Equal(t, "image (1).png", storedName, "the browser's encodeURIComponent name is stored as chosen")
	_, err = pool.Exec(t.Context(), `DELETE FROM file WHERE id=$1`, claims.FileID)
	require.NoError(t, err)
	recreated := putFile(t, target, requested.Token, "application/pdf", content)
	require.Equal(t, http.StatusCreated, recreated.status, recreated.body)
	require.Equal(t, claims.FileID.String(), recreated.body["id"])
	var state string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT attachment_state FROM file WHERE id=$1`, claims.FileID).Scan(&state))
	require.Equal(t, "attached", state, "recreating the file re-executes the attachment grant")
	require.Equal(t, http.StatusNotFound, get(base+"/internal/files"), "the public listener serves no internal route")
	cancel()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("file server did not stop")
	}
}

// abortStartedUpload sends a recognizable prefix through a real connection, then closes the
// write side before the declared body ends. Wait for File to finish handling the truncated body.
func abortStartedUpload(t *testing.T, target, token string) {
	t.Helper()
	endpoint, err := url.Parse(target)
	require.NoError(t, err)
	address, err := net.ResolveTCPAddr("tcp", endpoint.Host)
	require.NoError(t, err)
	conn, err := net.DialTCP("tcp", nil, address)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	prefix := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("x"), 8<<10)...)
	_, err = fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/pdf\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		endpoint.RequestURI(), endpoint.Host, token, len(prefix)+1)
	require.NoError(t, err)
	_, err = conn.Write(prefix)
	require.NoError(t, err)
	require.NoError(t, conn.CloseWrite())
	reply, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = reply.Body.Close() }()
	require.GreaterOrEqual(t, reply.StatusCode, http.StatusBadRequest)
}

// startFileContainer runs the file container against the pool with an allow-all core and one fs target at storageRoot.
func startFileContainer(t *testing.T, pool *pgxpool.Pool, storageRoot string) string {
	t.Helper()
	return startFileContainerAt(t, pool, storageRoot, t.TempDir())
}

func testkitPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	fileEnv(t)
	return testkit.RegistryDatabase(t)
}

func startFileContainerAt(t *testing.T, pool *pgxpool.Pool, storageRoot, cacheDirectory string) string {
	t.Helper()
	return serveFileTestContainer(t, fileContainerEnv(t, pool, storageRoot, cacheDirectory))
}

func serveFileTestContainer(t *testing.T, port string) string {
	t.Helper()
	return serveFileTestContainerLogged(t, port, zap.NewNop())
}

func serveFileTestContainerLogged(t *testing.T, port string, logger *zap.Logger) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- run(ctx, logger) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("file server did not stop")
		}
	})
	base := "http://127.0.0.1:" + port
	// the two listeners bind in their own goroutines, so a live public listener does not mean the internal one accepts yet
	require.Eventually(t, func() bool {
		if get(base+"/live") != http.StatusOK {
			return false
		}
		conn, err := net.DialTimeout("tcp", os.Getenv("FILE_INTERNAL_ADDRESS"), time.Second) //nolint:gosec // mounted test listener
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	return base
}

// fileContainerEnv points a file container at the test database, one fs target, a stub core and the cache directory; it
// returns the public port.
func fileContainerEnv(t *testing.T, pool *pgxpool.Pool, storageRoot, cacheDirectory string) string {
	t.Helper()
	return configureFileContainer(t, pool, storageRoot, cacheDirectory, freeAddress(t))
}

// fileProcessEnv selects two distinct ports below the ephemeral range. The child binds both after the probes close.
func fileProcessEnv(t *testing.T, pool *pgxpool.Pool, storageRoot, cacheDirectory string) string {
	t.Helper()
	public := listenBelowEphemeral(t)
	defer func() { require.NoError(t, public.Close()) }()
	internal := listenBelowEphemeral(t)
	defer func() { require.NoError(t, internal.Close()) }()
	t.Setenv("FILE_INTERNAL_ADDRESS", internal.Addr().String())
	return configureFileContainer(t, pool, storageRoot, cacheDirectory, public.Addr().String())
}

// configureFileContainer points the file server at its test database, FS target, stub Core and cache.
func configureFileContainer(t *testing.T, pool *pgxpool.Pool, storageRoot, cacheDirectory, publicAddress string) string {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('upload','fs',$1)`, storageRoot)
	require.NoError(t, err)
	core := startCore(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	_, port, err := net.SplitHostPort(publicAddress)
	require.NoError(t, err)
	databaseURL, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	databaseURL.Path = "/" + pool.Config().ConnConfig.Database
	t.Setenv("DATABASE_URL", databaseURL.String())
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://"+core)
	t.Setenv("FILE_CACHE_DIR", cacheDirectory)
	t.Setenv("FILE_CACHE_BYTES", "1048576")
	t.Setenv("FILE_PORT", port)
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	return port
}

// TestUploadKeepsPersistedNamesAndChargesQuotaAtPublication is the mounted replay, expiry and quota witness:
// a content hash already prepared keeps its persisted blob name, which differs from the hash; an expired token is refused at
// request start; within the headroom the upload is admitted, and a quota reached after the token was minted refuses the
// publication after the durable put with the prepared blob and its bytes retained.
func TestUploadKeepsPersistedNamesAndChargesQuotaAtPublication(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	storageRoot := t.TempDir()
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	base := startFileContainer(t, pool, storageRoot)
	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	pdf := func(label string) []byte {
		return []byte("%PDF-1.4\n% " + label + " " + uuid.NewString() + "\n%%EOF\n")
	}
	mint := func(content []byte) app.UploadAuthorizationToken {
		t.Helper()
		token, err := uploads.Request(actor, attachmentUploadRequest(owner, "application/pdf", int64(len(content))))
		require.NoError(t, err)
		return token
	}

	prepared := pdf("prepared")
	hash := sha256.Sum256(prepared)
	distinct := sha256.Sum256([]byte("persisted:" + uuid.NewString()))
	persisted := hex.EncodeToString(distinct[:])
	_, err := pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size) VALUES($1,$2,$3)`, hash[:], persisted, len(prepared))
	require.NoError(t, err)
	token := mint(prepared)
	created := putFile(t, base+token.URL, token.Token, "application/pdf", prepared)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	stored, err := os.ReadFile(filepath.Join(storageRoot, storage.BlobPath(persisted))) //nolint:gosec // the test's own storage root
	require.NoError(t, err, "the bytes go to the blob's persisted name")
	require.Equal(t, prepared, stored)
	namer, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	stage, err := namer.Stage(t.Context())
	require.NoError(t, err)
	_, err = stage.Write(prepared)
	require.NoError(t, err)
	computed := stage.Name()
	require.NoError(t, stage.Discard())
	_, err = os.Stat(filepath.Join(storageRoot, storage.BlobPath(computed)))
	require.ErrorIs(t, err, os.ErrNotExist, "never to a name recomputed from the stage")
	var state string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state FROM blob_replica WHERE content_hash=$1 AND target='upload'`, hash[:]).Scan(&state))
	require.Equal(t, "present", state)
	code, _, downloaded := fetch(t, base+"/api/files/"+created.body["id"].(string))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, prepared, downloaded, "the ledger and the bytes agree")

	expiredClaims, err := signer.VerifyUpload(t.Context(), token.Token, time.Now())
	require.NoError(t, err)
	expired, err := signer.SignUpload(t.Context(), expiredClaims, time.Now().Add(-2*app.UploadTokenTTL))
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, putFile(t, base+token.URL, expired, "application/pdf", pdf("expired")).status)

	within := pdf("within")
	var used int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT COALESCE(sum(size),0) FROM file WHERE bucket_id=$1`, owner).Scan(&used))
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, owner, used+int64(len(within)))
	require.NoError(t, err)
	token = mint(within)
	require.Equal(t, http.StatusCreated, putFile(t, base+token.URL, token.Token, "application/pdf", within).status, "exactly the headroom")

	over := pdf("over")
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	token = mint(over)
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT sum(size) FROM file WHERE bucket_id=$1) WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	refused := putFile(t, base+token.URL, token.Token, "application/pdf", over)
	require.Equal(t, http.StatusConflict, refused.status)
	require.Equal(t, "storage_quota_exceeded", refused.body["error"])
	overHash := sha256.Sum256(over)
	var committed bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT committed FROM blob WHERE content_hash=$1`, overHash[:]).Scan(&committed))
	require.False(t, committed, "the prepared blob stays tracked after the refused publication")
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE content_hash=$1`, overHash[:]).Scan(&rows))
	require.Zero(t, rows)

	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	token = mint(nil)
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	empty := putFile(t, base+token.URL, token.Token, "application/pdf", nil)
	require.Equal(t, http.StatusConflict, empty.status, "a zero quota admits nothing, not even an empty file")
	require.Equal(t, "storage_quota_exceeded", empty.body["error"])
}

func TestUploadCompletesInlineGrantWithoutCheckingPermissionAgain(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	base := startFileContainer(t, pool, t.TempDir())
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}
	content := []byte("%PDF-1.4\n% inline grant\n%%EOF\n")
	input := attachmentUploadRequest(owner, "application/pdf", int64(len(content)))
	input.Destination.Slot = "inline"
	grant, err := uploads.Request(ctx, input)
	require.NoError(t, err)
	claims, err := signer.VerifyUpload(ctx, grant.Token, time.Now())
	require.NoError(t, err)
	beyondQuota, err := uploads.Request(ctx, input)
	require.NoError(t, err)
	beyondClaims, err := signer.VerifyUpload(ctx, beyondQuota.Token, time.Now())
	require.NoError(t, err)

	// If completion invokes either verdict in this fixture, the mounted PUT fails.
	_, err = pool.Exec(ctx, `CREATE OR REPLACE FUNCTION public.authz_evaluate(p_demands public.authz_demand[],p_proofs boolean DEFAULT false)
 RETURNS SETOF public.authz_decision LANGUAGE plpgsql STABLE SECURITY DEFINER AS $$
 BEGIN RAISE EXCEPTION 'unexpected owner permission evaluation at upload completion'; END $$;
 CREATE OR REPLACE FUNCTION public.file_access_set(p_actor uuid,p_files uuid[])
 RETURNS TABLE(id uuid,can_read boolean,can_read_upload_metadata boolean,can_admin boolean)
 LANGUAGE plpgsql STABLE SECURITY INVOKER AS $$
 BEGIN RAISE EXCEPTION 'unexpected file permission evaluation at upload completion'; END $$;`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, owner, len(content))
	require.NoError(t, err)
	created := putFile(t, base+grant.URL, grant.Token, "application/pdf", content)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	require.Equal(t, claims.FileID.String(), created.body["id"])
	var state string
	require.NoError(t, pool.QueryRow(ctx, `SELECT attachment_state FROM file WHERE id=$1 AND owner_entity_id=$2 AND created_by=$2`, claims.FileID, owner).Scan(&state))
	require.Equal(t, "attached", state)
	require.Equal(t, http.StatusOK, putFile(t, base+grant.URL, grant.Token, "application/pdf", content).status)
	refused := putFile(t, base+beyondQuota.URL, beyondQuota.Token, "application/pdf", content)
	require.Equal(t, http.StatusConflict, refused.status, refused.body)
	require.Equal(t, "storage_quota_exceeded", refused.body["error"])
	var rows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, beyondClaims.FileID).Scan(&rows))
	require.Zero(t, rows)
}
