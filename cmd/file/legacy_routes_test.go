package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
)

type disconnectedLegacyReader struct{ *httptest.ResponseRecorder }

func (disconnectedLegacyReader) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type legacyDeleteTrace struct{}
type legacyDeleteTraceKey struct{}

func (legacyDeleteTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if statements, ok := ctx.Value(legacyDeleteTraceKey{}).(*[]pgx.TraceQueryStartData); ok {
		*statements = append(*statements, data)
	}
	return ctx
}

func (legacyDeleteTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type legacyFixture struct {
	t      *testing.T
	router chi.Router
	bucket uuid.UUID
}

type legacyBytes struct {
	*bytes.Reader
	io.Closer
}

// legacyVariants answers the cached size levels as the vips build's cache does: a BMP's or an AVIF's card copy, and the stored
// bytes of an image already within its level.
func legacyVariants(cache *storage.Cache) func(context.Context, string, string, app.Blob, []app.BlobStorage) (app.BlobReader, bool, error) {
	return func(ctx context.Context, level, mime string, blob app.Blob, sources []app.BlobStorage) (app.BlobReader, bool, error) {
		if level == "card" && (mime == "image/bmp" || mime == "image/avif") {
			return legacyBytes{bytes.NewReader([]byte("cached copy")), io.NopCloser(nil)}, true, nil
		}
		reader, err := cache.Open(ctx, blob, sources)
		return reader, false, err
	}
}

func (f legacyFixture) call(method, path, body string) (int, map[string]any) {
	f.t.Helper()
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, httptest.NewRequestWithContext(f.t.Context(), method, path, strings.NewReader(body)))
	var decoded map[string]any
	require.NoError(f.t, json.Unmarshal(response.Body.Bytes(), &decoded), response.Body.String())
	return response.Code, decoded
}

// TestKeptLegacyInternalRoutes is the witness of the kept internal routes over the canonical services,
// file-service's route tests in shape: PATCH renames the upload name under its bucket precondition and refuses every legacy
// field no canonical service changes; DELETE runs the canonical deletion with no caller-privilege verdict, the internal caller
// having authorized already, while its business refusals stand; content-batch answers each id in request order.
func TestKeptLegacyInternalRoutes(t *testing.T) {
	pool := testkitPool(t)
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = legacyDeleteTrace{}
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	var credentials int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1`, system).Scan(&credentials))
	require.Zero(t, credentials)
	root := t.TempDir()
	var bucket uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT entity_bucket(platform_id())`).Scan(&bucket))
	paths := map[uuid.UUID]string{}
	planted := func(content, reference string, carried bool) uuid.UUID {
		t.Helper()
		file, hash := uuid.New(), sha256.Sum256([]byte(content))
		nameSum := sha256.Sum256([]byte("blob-name:" + content))
		name := hex.EncodeToString(nameSum[:])
		path := filepath.Join(root, storage.BlobPath(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		paths[file] = path
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{`SET LOCAL session_replication_role=replica`, nil},
				{`INSERT INTO storage_target(name,kind,endpoint) VALUES('upload','fs',$1) ON CONFLICT DO NOTHING`, []any{root}},
				{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true)`, []any{hash[:], name, len(content)}},
				{`INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'upload','present')`, []any{hash[:]}},
				{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'text/plain',$4,'upload.txt','{"format":"text/plain","format_version":1}','00000000-0000-0000-0000-00000000000b','attached')`,
					[]any{file, bucket, hash[:], len(content)}},
				{`UPDATE file SET owner_entity_id=platform_id() WHERE id=$1`, []any{file}},
			} {
				if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
					return err
				}
			}
			if reference == "message" {
				// a chat message's media is the message's own reference (file references contract (e))
				if _, err := tx.Exec(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,payload,media_file_id,media_locator_id)
 VALUES(gen_random_uuid(),1,gen_random_uuid(),'{}',$1,gen_random_uuid())`, file); err != nil {
					return err
				}
			}
			if carried {
				_, err := tx.Exec(t.Context(), `INSERT INTO document(id,doc_type,content_file_id) VALUES(gen_random_uuid(),'office_text',$1)`, file)
				return err
			}
			return nil
		}))
		return file
	}
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	cache, err := storage.NewCache(t.Context(), t.TempDir(), 1<<20, app.FileCachePolicy{MaxResidence: 3600e9, ReconcileInterval: 60e9}, store)
	require.NoError(t, err)
	router := chi.NewRouter()
	legacyRoutes(router, &legacyHandler{store: store, deletes: &app.FileDeleteService{Repository: store},
		download: &app.FileDownloadService{Repository: store, Cache: cache, Targets: map[string]app.BlobStorage{"upload": target}, Variant: legacyVariants(cache)},
		system:   system, logger: zap.NewNop()})
	f := legacyFixture{t: t, router: router, bucket: bucket}

	plain := planted("plain bytes "+uuid.NewString(), "attachment", false)
	status, body := f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"renamed.txt"}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, map[string]any{"id": plain.String(), "storageBucketId": bucket.String(), "temporaryLocation": false, "displayName": "renamed.txt"}, body)
	var stored string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT name FROM file WHERE id=$1`, plain).Scan(&stored))
	require.Equal(t, "renamed.txt", stored)
	status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"renamed.txt","expectedStorageBucketId":"`+bucket.String()+`"}`)
	require.Equal(t, http.StatusOK, status, "an unchanged name is an idempotent success")
	status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"other.txt","expectedStorageBucketId":"`+uuid.NewString()+`"}`)
	require.Equal(t, http.StatusConflict, status)
	for _, field := range []string{"authorizationId", "tagsetId", "externalReference", "updatedDate"} {
		status, body = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"`+field+`":null}`)
		require.Equal(t, http.StatusBadRequest, status, field)
		require.Contains(t, body["message"], field, "the refusal names the field")
	}
	status, body = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"temporaryLocation":true,"displayName":"must-not-change.txt"}`)
	require.Equal(t, http.StatusBadRequest, status, body)
	require.Contains(t, body["message"], "cannot erase the first attachment")
	status, body = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"temporaryLocation":false,"createdBy":null}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, "renamed.txt", body["displayName"], "the failed demotion must refuse the full patch")
	require.Equal(t, false, body["temporaryLocation"])

	temporary := planted("temporary "+uuid.NewString(), "attachment", false)
	_, err = pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=NULL WHERE id=$1`, temporary)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `UPDATE file SET attachment_state='never' WHERE id=$1`, temporary)
	require.NoError(t, err)
	status, body = f.call(http.MethodPatch, "/internal/file/"+temporary.String(), `{"temporaryLocation":true}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, true, body["temporaryLocation"])
	status, body = f.call(http.MethodPatch, "/internal/file/"+temporary.String(), `{"temporaryLocation":false}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, false, body["temporaryLocation"])
	status, body = f.call(http.MethodPatch, "/internal/file/"+temporary.String(), `{"temporaryLocation":true}`)
	require.Equal(t, http.StatusBadRequest, status, body)
	require.Contains(t, body["message"], "cannot erase the first attachment")

	for label, request := range map[string]string{"empty": `{}`, "unknown": `{"displayName":"x.txt","colour":"red"}`, "separator": `{"displayName":"a/b"}`,
		"null expected bucket": `{"displayName":"x.txt","expectedStorageBucketId":null}`,
		"nil bucket":           `{"storageBucketId":"` + uuid.Nil.String() + `"}`,
		"blank":                `{"displayName":"  "}`, "control": `{"displayName":"a\u0007b"}`, "trailing": `{"displayName":"x.txt"} {}`} {
		status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), request)
		require.Equal(t, http.StatusBadRequest, status, label)
	}
	status, _ = f.call(http.MethodPatch, "/internal/file/not-a-uuid", `{"displayName":"x.txt"}`)
	require.Equal(t, http.StatusNotFound, status)
	status, _ = f.call(http.MethodPatch, "/internal/file/"+uuid.NewString(), `{"displayName":"x.txt"}`)
	require.Equal(t, http.StatusNotFound, status)
	status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"a\u0000b"}`)
	require.Equal(t, http.StatusBadRequest, status, "nul")
	// a 2 MiB name: above the removed 1 MiB body and 512-byte name limits, judged by the name rules only
	longName := strings.Repeat("n", 2<<20)
	status, body = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"`+longName+`"}`)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, longName, body["displayName"])
	status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"renamed.txt"}`)
	require.Equal(t, http.StatusOK, status)

	other := planted("another "+uuid.NewString(), "attachment", false)
	_, err = pool.Exec(t.Context(), `UPDATE file SET content_metadata=content_metadata||'{"imageWidth":640,"imageHeight":480}' WHERE id=$1`, other)
	require.NoError(t, err)
	status, body = f.call(http.MethodPatch, "/internal/file/"+other.String(), `{"displayName":"picture.txt"}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{float64(640), float64(480)}, []any{body["imageWidth"], body["imageHeight"]}, "an image keeps its dimensions in the answer")
	// A renderer reads an image's cached size level by the hash it verified, naming the image MIME it verified (#245).
	var plainHash string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, plain).Scan(&plainHash))
	read := func(query string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/internal/blob/"+plainHash+"/content"+query, nil))
		return response
	}
	copied := read("?size=card&mime=image%2Fbmp")
	require.Equal(t, []any{http.StatusOK, "image/jpeg", "cached copy"}, []any{copied.Code, copied.Header().Get("Content-Type"), copied.Body.String()},
		"a BMP's cached copy is served as the JPEG it is")
	copied = read("?size=card&mime=image%2Favif")
	require.Equal(t, []any{http.StatusOK, "image/webp", "cached copy"}, []any{copied.Code, copied.Header().Get("Content-Type"), copied.Body.String()},
		"an AVIF's cached copy is served as the WebP it is")
	within := read("?size=small&mime=image%2Fpng")
	require.Equal(t, []any{http.StatusOK, "image/png"}, []any{within.Code, within.Header().Get("Content-Type")})
	require.True(t, strings.HasPrefix(within.Body.String(), "plain bytes "), "an image within the level: its verified stored bytes")
	for _, refused := range []string{"?size=huge&mime=image%2Fpng", "?size=card", "?size=card&mime=text%2Fplain"} {
		require.Equal(t, http.StatusBadRequest, read(refused).Code, refused)
	}
	lost := planted("lost "+uuid.NewString(), "attachment", false)
	corrupt := planted("corrupt "+uuid.NewString(), "attachment", false)
	require.NoError(t, os.Remove(paths[lost]))
	data, err := os.ReadFile(paths[corrupt])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[corrupt], bytes.ToUpper(data), 0o600)) //nolint:gosec // the test's own target
	for _, failed := range []struct {
		file   uuid.UUID
		path   string
		status int
	}{
		{lost, paths[lost], http.StatusNotFound},
		{corrupt, paths[corrupt], http.StatusInternalServerError},
	} {
		status, _ = f.call(http.MethodGet, "/internal/file/"+failed.file.String()+"/content", "")
		require.Equal(t, failed.status, status)
		var hash string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT encode(content_hash,'hex') FROM file WHERE id=$1`, failed.file).Scan(&hash))
		status, _ = f.call(http.MethodGet, "/internal/blob/"+hash+"/content", "")
		require.Equal(t, failed.status, status, failed.path)
	}
	status, body = f.call(http.MethodPost, "/internal/file/content-batch",
		`{"ids":["`+plain.String()+`","`+uuid.NewString()+`","`+plain.String()+`","`+other.String()+`","`+lost.String()+`","`+corrupt.String()+`"]}`)
	require.Equal(t, http.StatusOK, status, body)
	items := body["items"].([]any)
	require.Len(t, items, 6)
	require.Equal(t, "content not found", items[4].(map[string]any)["error"], "no target holds the bytes")
	require.Equal(t, "backend unavailable", items[5].(map[string]any)["error"], "bytes that fail verification are never served")
	found := func(i int) bool { answered, _ := items[i].(map[string]any)["found"].(bool); return answered }
	require.True(t, found(0))
	require.True(t, found(2), "a duplicate id is answered again")
	require.True(t, found(3))
	require.Equal(t, "document not found", items[1].(map[string]any)["error"])
	content, err := base64.StdEncoding.DecodeString(items[0].(map[string]any)["contentBase64"].(string))
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(content, []byte("plain bytes ")))
	disconnected := disconnectedLegacyReader{httptest.NewRecorder()}
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/internal/file/"+plain.String()+"/content", nil)
		router.ServeHTTP(disconnected, req)
	}, "a disconnected body is aborted instead of sending a second HTTP status")
	for label, request := range map[string]string{"empty": `{"ids":[]}`, "unknown": `{"ids":["` + plain.String() + `"],"more":1}`,
		"malformed id": `{"ids":["bad"]}`, "null id": `{"ids":["` + plain.String() + `",null]}`,
		"long malformed id": `{"ids":["` + strings.Repeat("x", 17<<10) + `"]}`} {
		status, _ = f.call(http.MethodPost, "/internal/file/content-batch", request)
		require.Equal(t, http.StatusBadRequest, status, label)
	}
	// 500 ids in a 19 KiB body: above the removed 256-id and 16 KiB request limits, every id is answered
	status, body = f.call(http.MethodPost, "/internal/file/content-batch",
		`{"ids":[`+strings.TrimSuffix(strings.Repeat(`"`+plain.String()+`",`, 500), ",")+`]}`)
	require.Equal(t, http.StatusOK, status, body)
	items = body["items"].([]any)
	require.Len(t, items, 500)
	for i := range items {
		require.True(t, found(i), "item %d", i)
	}
	limited := (&app.FileDownloadService{Repository: store, Cache: cache, Targets: map[string]app.BlobStorage{"upload": target}}).
		ReadContentBatch(app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system}), []uuid.UUID{plain, other}, 60)
	require.True(t, limited[0].Found)
	require.ErrorIs(t, limited[1].Err, app.ErrBatchContentLimit, "an item the remaining budget no longer fits")

	searchable := []byte("firstcell,secondcell\nnextrow")
	planted(string(searchable), "attachment", false)
	searchHash := sha256.Sum256(searchable)
	searchRoute := "/internal/blob/" + hex.EncodeToString(searchHash[:]) + "/search-text"
	extracted := httptest.NewRecorder()
	router.ServeHTTP(extracted, httptest.NewRequestWithContext(t.Context(), http.MethodGet, searchRoute+"?mime=text%2Fcsv", nil))
	require.Equal(t, http.StatusOK, extracted.Code)
	require.Contains(t, extracted.Body.String(), "firstcell secondcell")
	require.Contains(t, extracted.Body.String(), "nextrow")
	long := strings.Repeat("longcell,", 5000) + "tailcell"
	planted(long, "attachment", false)
	longHash := sha256.Sum256([]byte(long))
	whole := httptest.NewRecorder()
	router.ServeHTTP(whole, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/internal/blob/"+hex.EncodeToString(longHash[:])+"/search-text?mime=text%2Fcsv", nil))
	require.Equal(t, http.StatusOK, whole.Code)
	require.Contains(t, whole.Body.String(), "tailcell", "an Office body is served past the 32 KiB field bound")
	unsupported := httptest.NewRecorder()
	router.ServeHTTP(unsupported, httptest.NewRequestWithContext(t.Context(), http.MethodGet, searchRoute+"?mime=application%2Foctet-stream", nil))
	require.Equal(t, http.StatusUnsupportedMediaType, unsupported.Code)
	require.Empty(t, unsupported.Body.String())
	oversize := strings.Repeat("x", searchSourceLimit+1)
	planted(oversize, "attachment", false)
	oversizeHash := sha256.Sum256([]byte(oversize))
	oversizeRoute := "/internal/blob/" + hex.EncodeToString(oversizeHash[:]) + "/search-text?mime=text%2Fcsv"
	tooLarge := httptest.NewRecorder()
	router.ServeHTTP(tooLarge, httptest.NewRequestWithContext(t.Context(), http.MethodGet, oversizeRoute, nil))
	require.Equal(t, http.StatusRequestEntityTooLarge, tooLarge.Code)
	require.Empty(t, tooLarge.Body.String())

	chat := planted("chat "+uuid.NewString(), "message", false)
	status, _ = f.call(http.MethodDelete, "/internal/file/"+chat.String(), "")
	require.Equal(t, http.StatusForbidden, status, "no caller verdict, but a chat attachment is still media retirement's")
	content2 := planted("content "+uuid.NewString(), "attachment", true)
	status, _ = f.call(http.MethodDelete, "/internal/file/"+content2.String(), "")
	require.Equal(t, http.StatusNotFound, status, "a document's content is still not a deletable file")
	status, _ = f.call(http.MethodDelete, "/internal/file/not-a-uuid", "")
	require.Equal(t, http.StatusNotFound, status)
	status, _ = f.call(http.MethodDelete, "/internal/file/"+plain.String()+"?expectedStorageBucketId=not-a-uuid", "")
	require.Equal(t, http.StatusBadRequest, status)
	status, _ = f.call(http.MethodDelete, "/internal/file/"+plain.String()+"?expectedStorageBucketId="+uuid.NewString(), "")
	require.Equal(t, http.StatusConflict, status)
	var statements []pgx.TraceQueryStartData
	ctx := context.WithValue(t.Context(), legacyDeleteTraceKey{}, &statements)
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/internal/file/"+plain.String()+"?expectedStorageBucketId="+bucket.String(), nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	const actorOrVerdict = `(?i)\b(authz_\w+|file_access_set|bound_actor|set_write_actor|app\.(actor|requester|write_actor))\b`
	queryNames := make([]string, 0, len(statements))
	for _, statement := range statements {
		require.NotRegexp(t, actorOrVerdict, statement.SQL)
		name := pgscope.StatementName(statement.SQL)
		if name == "raw SQL" {
			queryNames = append(queryNames, statement.SQL)
			continue
		}
		var plan string
		require.NoError(t, pool.QueryRow(t.Context(), "EXPLAIN (VERBOSE, FORMAT JSON) "+statement.SQL, statement.Args...).Scan(&plan))
		require.NotRegexp(t, actorOrVerdict, plan, name)
		queryNames = append(queryNames, name)
	}
	require.Equal(t, []string{"begin isolation level read committed read write", "TrustedDeletableFile", "DetachFileReferences", "DeleteFileRows", "commit"}, queryNames)
	var remaining int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, plain).Scan(&remaining))
	require.Zero(t, remaining, "the deletion removes the row")
	storedBytes, err := os.ReadFile(paths[plain]) //nolint:gosec // the test's own target
	require.NoError(t, err)
	require.Equal(t, content, storedBytes, "removing the last file row preserves its durable bytes")
	hash := sha256.Sum256(content)
	var replicaState string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state FROM blob_replica WHERE content_hash=$1 AND target='upload'`, hash[:]).Scan(&replicaState))
	require.Equal(t, "present", replicaState)
	status, _ = f.call(http.MethodDelete, "/internal/file/"+plain.String(), "")
	require.Equal(t, http.StatusNotFound, status)
	status, _ = f.call(http.MethodPatch, "/internal/file/"+plain.String(), `{"displayName":"late.txt"}`)
	require.Equal(t, http.StatusNotFound, status, "a deleted file is not renamed")
}

// TestKeptInternalRoutesAreNeverPublic is the content-batch exception's mounted condition: the kept
// internal routes answer on the internal listener only, and the public router answers 404 for each, so no browser reaches a
// read that carries no verdict.
func TestKeptInternalRoutesAreNeverPublic(t *testing.T) {
	pool := testkitPool(t)
	base, internal := startFileContainer(t, pool, t.TempDir())
	call := func(client *http.Client, method, url, body string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body)) //nolint:gosec // the test's own listeners
		require.NoError(t, err)
		response, err := client.Do(request) //nolint:gosec // the test's own listeners
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		var answer bytes.Buffer
		_, err = answer.ReadFrom(response.Body)
		require.NoError(t, err)
		return response.StatusCode, answer.String()
	}
	missing := uuid.NewString()
	for _, route := range []struct{ method, path, body, internalAnswer string }{
		{http.MethodPost, "/internal/file/content-batch", `{"ids":[]}`, "ids must not be empty"},
		{http.MethodPatch, "/internal/file/" + missing, `{}`, "no fields to update"},
		{http.MethodDelete, "/internal/file/" + missing, ``, "document not found"},
	} {
		status, _ := call(http.DefaultClient, route.method, base+route.path, route.body)
		require.Equal(t, http.StatusNotFound, status, "public "+route.method+" "+route.path)
		_, answer := call(h2cClient(), route.method, internal+route.path, route.body)
		require.Contains(t, answer, route.internalAnswer, "internal "+route.method+" "+route.path)
	}
}
