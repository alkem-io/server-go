package main

import (
	"crypto/sha256"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestRunReplicatesAnUploadToEveryTarget is the mounted witness: with two enabled fs targets, an
// upload published on the first accepting target reaches the other on the replication tick; both ledger rows end present
// and both targets hold the bytes under the blob's persisted name.
func TestRunReplicatesAnUploadToEveryTarget(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	t.Setenv("FILE_REPLICA_INTERVAL", "20ms")
	first, second := t.TempDir(), t.TempDir()
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('second','fs',$1)`, second)
	require.NoError(t, err)
	base, _ := startFileContainer(t, pool, first)

	content := []byte("%PDF-1.4\n% replicated " + uuid.NewString() + "\n%%EOF\n")
	actor := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	token, err := (&app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}).
		Request(actor, attachmentUploadRequest(owner, "application/pdf", int64(len(content))))
	require.NoError(t, err)
	created := putFile(t, base+token.URL, token.Token, "application/pdf", content)
	require.Equal(t, http.StatusCreated, created.status, created.body)

	hash := sha256.Sum256(content)
	require.Eventually(t, func() bool {
		var present int
		err := pool.QueryRow(t.Context(), `SELECT count(*) FROM blob_replica WHERE content_hash=$1 AND state='present'`, hash[:]).Scan(&present)
		return err == nil && present == 2
	}, 10*time.Second, 20*time.Millisecond, "the replication tick fills the other target")
	var name string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT name FROM blob WHERE content_hash=$1`, hash[:]).Scan(&name))
	for _, root := range []string{first, second} {
		stored, err := os.ReadFile(filepath.Join(root, storage.BlobPath(name))) //nolint:gosec // the test's own storage roots
		require.NoError(t, err)
		require.Equal(t, content, stored)
	}
}
