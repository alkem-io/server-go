package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// TestDraftSweepRemovesOnlyDraftsPastTheirGrace: the sweep core runs turns a draft past its expiry
// and not updated for a whole configured draft lifetime into a tombstone, and keeps a draft inside its grace, a live draft and a
// document that is no draft.
func TestDraftSweepRemovesOnlyDraftsPastTheirGrace(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	for _, statement := range []struct {
		document         uuid.UUID
		expires, updated string
	}{
		{f.whiteboard, "now()-interval '1 hour'", "now()-interval '8 days'"},
		{f.memo, "now()-interval '1 hour'", "now()-interval '1 day'"},
		{f.publicBoard, "now()+interval '1 day'", "now()-interval '30 days'"},
		{f.office, "NULL", "now()-interval '30 days'"},
	} {
		_, err := f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=`+statement.expires+`,updated_at=`+statement.updated+` WHERE id=$1`,
			statement.document)
		require.NoError(t, err)
	}
	sweep := &app.DraftSweepService{Tx: f.documents.Tx, Actor: f.coreActor, Interval: time.Hour, Logger: zap.NewNop()}
	removed, err := sweep.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	kinds := map[uuid.UUID]string{}
	for _, id := range []uuid.UUID{f.whiteboard, f.memo, f.publicBoard, f.office} {
		var kind string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_type::text FROM entity WHERE id=$1`, id).Scan(&kind))
		kinds[id] = kind
	}
	require.Equal(t, map[uuid.UUID]string{f.whiteboard: "tombstone", f.memo: "document", f.publicBoard: "document", f.office: "document"}, kinds)
	removed, err = sweep.Sweep(t.Context())
	require.NoError(t, err)
	require.Zero(t, removed, "a repeated pass finds nothing")
	done, err := sweep.Remove(t.Context(), f.whiteboard)
	require.NoError(t, err)
	require.False(t, done, "an earlier sweep removed the same candidate")
	requireDocumentDeletionFacts(t, f, f.whiteboard, 1)

	// a renewal committed after the listing and before the removal keeps the draft (the statement-time predicate)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()-interval '1 hour',updated_at=now()-interval '8 days' WHERE id=$1`, f.memo)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()+interval '7 days',updated_at=now() WHERE id=$1`, f.memo)
	require.NoError(t, err)
	done, err = sweep.Remove(t.Context(), f.memo)
	require.NoError(t, err)
	require.False(t, done, "a renewed draft is no longer eligible")
	var kind string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_type::text FROM entity WHERE id=$1`, f.memo).Scan(&kind))
	require.Equal(t, "document", kind)
	requireDocumentDeletionFacts(t, f, f.memo, 0)
}

func TestConfiguredDraftLifetimeAppliesToCreationAndSweep(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte("shared: {document_draft_ttl: 6h}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	f := newDocumentFixture(t)

	id, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Six hours", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT"})
	require.Empty(t, codes)
	var expiry time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT draft_expires_at FROM document WHERE id=$1`, id).Scan(&expiry))
	require.WithinDuration(t, time.Now().Add(6*time.Hour), expiry, time.Minute)

	_, err := f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()-interval '1 hour', updated_at=now()-interval '8 hours' WHERE id=$1`, id)
	require.NoError(t, err)
	sweep := &app.DraftSweepService{Tx: f.documents.Tx, Actor: f.coreActor}
	done, err := sweep.Remove(t.Context(), id)
	require.NoError(t, err)
	require.True(t, done)
	requireDocumentDeletionFacts(t, f, id, 1)
}
