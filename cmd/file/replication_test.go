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
	"go.uber.org/zap"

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
	base := startFileContainer(t, pool, first)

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

// TestReplicationPassCopiesEveryDuePage: one pass copies every due row however many claim pages they fill (the removed
// per-pass cap of 1000 rows left the rest for later ticks); with a page of two, five rows take three pages of one pass.
func TestReplicationPassCopiesEveryDuePage(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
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
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES ('source','fs',$1,1),('sibling','fs',$2,2)`,
		sourceRoot, siblingRoot)
	require.NoError(t, err)
	hashes := make([][]byte, 5)
	for i := range hashes {
		blob := plantReplicaSource(t, ctx, pool, source, "page payload "+uuid.NewString())
		hashes[i] = blob.Hash[:]
	}
	replication := app.NewFileReplicationService(store, staging, map[string]app.BlobStorage{"source": source, "sibling": sibling}, zap.NewNop())
	require.NoError(t, replicateDue(ctx, replication, 2))
	var present int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM blob_replica WHERE target='sibling' AND state='present' AND content_hash=ANY($1)`,
		hashes).Scan(&present))
	require.Equal(t, len(hashes), present, "one pass made every due replica present")
}
