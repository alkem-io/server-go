package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func TestFileServiceRepairsLegacyMIME(t *testing.T) {
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	root := t.TempDir()
	port := fileContainerEnv(t, pool, root, t.TempDir())
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	file := func(name, mime string, body []byte, write bool) uuid.UUID {
		t.Helper()
		return plantLegacyRepairFile(t, pool, owner, target, name, mime, body, write)
	}
	office := file("Quarterly.XLSX", "application/octet-stream", []byte("PK archive file"), true)
	zero := file("empty.docx", "text/plain", nil, true)
	notZip := file("wrong.odt", "text/plain", []byte("not a zip file"), true)
	ordinary := file("plain.txt", "text/plain", []byte("regular text"), true)
	startRepairServer(t, port)
	mime := func(id uuid.UUID) (value, format string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT mime,content_metadata->>'format' FROM file WHERE id=$1`, id).Scan(&value, &format))
		return value, format
	}
	contentType, format := mime(office)
	require.Equal(t, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", contentType)
	require.Equal(t, contentType, format)
	for _, untouched := range []uuid.UUID{zero, notZip, ordinary} {
		contentType, format := mime(untouched)
		require.Equal(t, "text/plain", contentType)
		require.Equal(t, contentType, format)
	}
}

func startRepairServer(t *testing.T, port string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, zap.NewNop()) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("file service did not shut down")
		}
	})
	require.Eventually(t, func() bool { return get("http://127.0.0.1:"+port+"/live") == http.StatusOK }, 10*time.Second, 20*time.Millisecond)
}

func plantLegacyRepairFile(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID, target *storage.Local, name, mime string, body []byte, write bool) uuid.UUID {
	t.Helper()
	stage, err := target.Stage(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, stage.Discard()) }()
	_, err = stage.Write(body)
	require.NoError(t, err)
	blobName := stage.Name()
	if write {
		require.NoError(t, target.Put(t.Context(), blobName, stage))
	}
	hash := sha256.Sum256(body)
	id := uuid.New()
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true)
 ON CONFLICT DO NOTHING`, hash[:], blobName, len(body))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'upload','present')
 ON CONFLICT DO NOTHING`, hash[:])
	require.NoError(t, err)
	metadata, err := json.Marshal(struct {
		Format  string `json:"format"`
		Version int    `json:"format_version"`
	}{mime, 1})
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,attachment_state)
 VALUES($1,$2,$3,$4,$5,$6,$7,'attached')`, id, owner, hash[:], mime, len(body), name, metadata)
	require.NoError(t, err)
	return id
}

func TestFileServeContinuesWhenTheLegacyRepairScanFails(t *testing.T) {
	pool := testkitPool(t)
	// The isolated test database emulates an unavailable scan after configuration and the registry have loaded.
	_, err := pool.Exec(t.Context(), `ALTER TABLE file RENAME COLUMN name TO unavailable_name`)
	require.NoError(t, err)
	base := startFileContainer(t, pool, t.TempDir())
	require.Equal(t, http.StatusOK, get(base+"/live"))
	require.Equal(t, 1, realMain(t.Context(), "sweep-dims"), "a dedicated sweep must report the scan failure")
}
