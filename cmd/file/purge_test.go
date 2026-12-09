package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func TestRunRetainsDurableBlobsWithoutFiles(t *testing.T) {
	pool := testkitPool(t)
	enabled, disabled, added := t.TempDir(), t.TempDir(), t.TempDir()
	plant := func(root, label string) (string, string) {
		t.Helper()
		sum := sha256.Sum256([]byte("blob-name:" + label))
		name := hex.EncodeToString(sum[:])
		path := filepath.Join(root, storage.BlobPath(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(label), 0o600))
		return name, path
	}
	committed, onEnabled := plant(enabled, "committed")
	_, onDisabled := plant(disabled, "committed")
	prepared, preparedPath := plant(enabled, "prepared")
	committedHash, preparedHash := sha256.Sum256([]byte("committed")), sha256.Sum256([]byte("prepared"))
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,enabled) VALUES('primary','fs',$1,true),('retired','fs',$2,false)`, enabled, disabled)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed,created_at) VALUES
 ($1,$2,9,true,now()),($3,$4,8,false,now()-interval '25 hours')`, committedHash[:], committed, preparedHash[:], prepared)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state,attempts) VALUES
 ($1,'primary','present',0),($1,'retired','present',0),($2,'primary','pending',1)`, committedHash[:], preparedHash[:])
	require.NoError(t, err)
	cache := t.TempDir()
	_, cached := plant(filepath.Join(cache, "cache"), "committed")
	startFileContainerAt(t, pool, added, cache)
	require.FileExists(t, cached, "startup reconciliation keeps a verified cache entry for the retained blob")

	require.Eventually(t, func() bool {
		var completed bool
		err := pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM blob_replica WHERE content_hash=$1 AND target='upload' AND state='present')`, committedHash[:]).Scan(&completed)
		return err == nil && completed
	}, 10*time.Second, 20*time.Millisecond, "an unreferenced committed blob still replicates")
	for path, expected := range map[string]string{onEnabled: "committed", onDisabled: "committed", preparedPath: "prepared",
		filepath.Join(added, storage.BlobPath(committed)): "committed"} {
		stored, err := os.ReadFile(path) //nolint:gosec // the test's own target roots
		require.NoError(t, err)
		require.Equal(t, expected, string(stored))
	}
	var committedState bool
	var attempts int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT b.committed,r.attempts FROM blob b JOIN blob_replica r USING(content_hash)
 WHERE b.content_hash=$1 AND r.target='primary'`, preparedHash[:]).Scan(&committedState, &attempts))
	require.False(t, committedState)
	require.Equal(t, 1, attempts, "an abandoned upload keeps its ledger and attempted replica")
}
