package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func download(t *testing.T, url string, header map[string]string) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
	for key, value := range header {
		request.Header.Set(key, value)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header, body
}

// TestRunServesOccurrencesRevalidationsAndLargeBlobs is the mounted witness through the running container on a blob
// whose name differs from its content hash: an occurrence's display name sets the disposition; a revalidation with the
// ETag is 304 with the hardening; a blob above the cache's byte limit is served whole and by Range from a verified stage.
func TestRunServesOccurrencesRevalidationsAndLargeBlobs(t *testing.T) {
	pool := testkitPool(t)
	storageRoot := t.TempDir()
	content := bytes.Repeat([]byte("large blob above the cache limit "), 48*1024)
	require.Greater(t, len(content), 1048576, "FILE_CACHE_BYTES is 1 MiB in the test container")
	hash := sha256.Sum256(content)
	nameSum := sha256.Sum256([]byte("blob-name:large download"))
	name := hex.EncodeToString(nameSum[:])
	path := filepath.Join(storageRoot, storage.BlobPath(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, content, 0o600))
	file, owner := uuid.New(), uuid.New()
	base, _ := startFileContainer(t, pool, storageRoot)
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash),
 r AS (INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'upload','present' FROM b)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $4,entity_bucket(platform_id()),content_hash,'video/mp4',$3,'upload-name.mp4','{"format":"video/mp4","format_version":1}',
  '00000000-0000-0000-0000-00000000000b','attached' FROM b`, hash[:], name, len(content), file); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, owner, file); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO gallery_item(owner_entity_id,file_id,display_name) VALUES($1,$2,'Talk.mp4')`, owner, file)
		return err
	}))

	url := base + "/api/files/" + file.String()
	status, named, body := download(t, url+"?owner="+owner.String()+"&slot=gallery", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, `inline; filename="Talk.mp4"; filename*=UTF-8''Talk.mp4`, named.Get("Content-Disposition"))
	require.Equal(t, content, body, "an above-limit blob is served whole from its verified stage")
	etag := `"` + hex.EncodeToString(hash[:]) + `"`
	require.Equal(t, etag, named.Get("ETag"))

	status, bytesOnly, _ := download(t, url, map[string]string{"If-None-Match": etag})
	require.Equal(t, http.StatusNotModified, status)
	require.Equal(t, "inline", bytesOnly.Get("Content-Disposition"), "no occurrence, no filename")
	require.Equal(t, "nosniff", bytesOnly.Get("X-Content-Type-Options"))

	status, ranged, slice := download(t, url, map[string]string{"Range": "bytes=1048570-1048579"})
	require.Equal(t, http.StatusPartialContent, status)
	require.Equal(t, "bytes 1048570-1048579/"+named.Get("Content-Length"), ranged.Get("Content-Range"))
	require.Equal(t, content[1048570:1048580], slice)
	require.NotEmpty(t, ranged.Get("X-Request-Id"), "the serving shell's request id")
}
