package http_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type fileBudgetTarget struct {
	*storage.Local
	reads atomic.Int32
}

func (s *fileBudgetTarget) Open(ctx context.Context, name string) (app.BlobReader, error) {
	s.reads.Add(1)
	return s.Local.Open(ctx, name)
}

func TestFileRevalidationSQLBudgetAndHeaders(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	payload := []byte("<svg/>")
	hash := sha256.Sum256(payload)
	blobName := sha256.Sum256([]byte("revalidation headers"))
	file := uuid.New()
	var owner uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT platform_id()").Scan(&owner))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "INSERT INTO storage_target(name,kind,endpoint) VALUES('headers','fs','/unused')"); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash
), replica AS (INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'headers','present' FROM b)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,attachment_state)
 SELECT $4,entity_bucket($5),content_hash,'image/svg+xml',$3,'original.svg','{"format":"image/svg+xml","format_version":1}','attached' FROM b`,
			hash[:], hex.EncodeToString(blobName[:]), len(payload), file, owner); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO gallery_item(owner_entity_id,file_id,display_name) VALUES($1,$2,'Annual report.svg')`, owner, file)
		return err
	}))

	cfg := pool.Config()
	cfg.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)

	verdict, err := fileverdict.NewCoreVerdictClient(fixedVerdict{})
	require.NoError(t, err)
	cache := &countingCache{data: payload}
	router := chi.NewRouter()
	store := postgres.NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	download := &app.FileDownloadService{Verdicts: verdict, Cache: cache, Repository: store}
	httpadapter.FileDownloadRoutes(router, download, zap.NewNop())

	path := "/api/files/" + file.String()
	named := path + "?owner=" + owner.String() + "&slot=gallery"
	etag := `"` + hex.EncodeToString(hash[:]) + `"`
	request := func(path, validator string, wantQueries int) *httptest.ResponseRecorder {
		t.Helper()
		stats := new(app.SQLStats)
		req := httptest.NewRequestWithContext(app.WithSQLStats(t.Context(), stats), http.MethodGet, path, nil)
		req.Header.Set("If-None-Match", validator)
		req.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		count, _ := stats.Snapshot()
		t.Logf("If-None-Match=%q HTTP=%d File SQL=%d transaction controls=%d", validator, response.Code, count, stats.Controls())
		require.Equal(t, wantQueries, count)
		require.Zero(t, stats.Controls(), "the File query runs in autocommit")
		return response
	}
	for _, tc := range []struct{ path, disposition string }{
		{path, "attachment"},
		{named, `attachment; filename="Annual report.svg"; filename*=UTF-8''Annual%20report.svg`},
	} {
		response := request(tc.path, etag, 1)
		require.Equal(t, http.StatusNotModified, response.Code)
		require.Empty(t, response.Body.Bytes())
		require.Equal(t, http.Header{
			"Cache-Control":          {"private, no-cache"},
			"Content-Disposition":    {tc.disposition},
			"Etag":                   {etag},
			"X-Content-Type-Options": {"nosniff"},
		}, response.Header(), "the exact 304 sends the original public headers")
	}
	require.Zero(t, cache.opens.Load(), "the exact match opens no bytes")

	stale := request(named, `"`+strings.Repeat("0", 64)+`"`, 1)
	require.Equal(t, http.StatusOK, stale.Code)
	require.Equal(t, payload, stale.Body.Bytes())
	require.Equal(t, etag, stale.Header().Get("ETag"))

	// ServeContent still handles a weak, list or wildcard validator after the ordinary byte path.
	for _, validator := range []string{"W/" + etag, `"another", ` + etag, "*"} {
		response := request(named, validator, 1)
		require.Equal(t, http.StatusNotModified, response.Code)
	}
	require.EqualValues(t, 4, cache.opens.Load())

	local, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	target := &fileBudgetTarget{Local: local}
	stage, err := local.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = stage.Write(payload)
	require.NoError(t, err)
	require.NoError(t, local.Put(t.Context(), hex.EncodeToString(blobName[:]), stage))
	download.Cache, err = storage.NewCache(t.Context(), t.TempDir(), 1024, app.FileCachePolicy{MaxResidence: time.Hour}, store)
	require.NoError(t, err)
	download.Targets = map[string]app.BlobStorage{"headers": target}
	for _, phase := range []string{"cold", "cache hit"} {
		t.Logf("%s GET", phase)
		response := request(named, "", 1)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, payload, response.Body.Bytes())
		require.Equal(t, http.Header{
			"Accept-Ranges":          {"bytes"},
			"Cache-Control":          {"private, no-cache"},
			"Content-Disposition":    {`attachment; filename="Annual report.svg"; filename*=UTF-8''Annual%20report.svg`},
			"Content-Length":         {strconv.Itoa(len(payload))},
			"Content-Type":           {"image/svg+xml"},
			"Etag":                   {etag},
			"X-Content-Type-Options": {"nosniff"},
		}, response.Header())
		require.EqualValues(t, 1, target.reads.Load(), "only the cold GET opens the replica")
	}
}
