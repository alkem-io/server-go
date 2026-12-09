package alkemio_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/session"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/secretbox"
	"github.com/alkem-io/server-go/internal/testkit"
)

var system = uuid.MustParse("00000000-0000-0000-0000-00000000000b")

// testKeys is one process's SECRETBOX setting, the same for every process of a deployment.
func testKeys(seed byte) deploymentconfig.SecretBox {
	key, err := secretbox.NewKey(1, bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		panic(err)
	}
	return deploymentconfig.SecretBox{ActiveVersion: 1, Keys: map[byte]secretbox.Key{1: key}}
}

type fixture struct {
	pool *pgxpool.Pool
	rows *postgres.Store
}

// newFixture is one database with a storage target; each store over it stands for one cmd/file process.
func newFixture(t *testing.T) *fixture {
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('fil3','fs','/fil3')`)
	require.NoError(t, err)
	return &fixture{pool: pool, rows: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())}
}

// store is one process's store; put, when given, is the blob put a publication runs.
func (f *fixture) store(put func(context.Context, string, string) error) *alkemio.Store {
	if put == nil {
		put = func(context.Context, string, string) error { return nil }
	}
	stage := func(_ context.Context, body io.Reader, _ string, _ bool) (app.TrustedFileStage, error) {
		content, err := io.ReadAll(body)
		hash, name := sha256.Sum256(content), sha256.Sum256(append([]byte("blob-name:"), content...))
		return app.TrustedFileStage{Blob: app.Blob{Name: hex.EncodeToString(name[:]), Hash: hash, Size: int64(len(content))},
			MIME: "application/pdf", Detected: "application/pdf", Metadata: []byte(`{"format":"application/pdf","format_version":1}`),
			StagedAt: time.Now(), Put: put, Discard: func() error { return nil }}, err
	}
	return &alkemio.Store{Context: app.WithActor(context.Background(), app.ActorContext{Requester: system, Effective: system}),
		Rows: f.rows, Stage: stage, Keys: testKeys(7)}
}

// pending inserts a pending content-signature attempt on the platform (which has a bucket), as core's request does, and returns the
// client state core sends with its start.
func (f *fixture) pending(t *testing.T) (uuid.UUID, string) {
	return f.pendingUntil(t, time.Now().Add(time.Hour))
}

func (f *fixture) pendingUntil(t *testing.T, deadline time.Time) (uuid.UUID, string) {
	id := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;`)
		if err == nil {
			_, err = tx.Exec(t.Context(), `INSERT INTO attestation(id,kind_id,subject_entity_id,issuer_actor_id,format,status,session)
 VALUES($1,gen_random_uuid(),platform_id(),$2,'pades','pending',jsonb_build_object('deadline',$3::timestamptz))`, id, system, deadline)
		}
		return err
	}))
	return id, strings.Join([]string{id.String(), uuid.NewString(), strings.Repeat("ab", 32), "/space/memo"}, ".")
}

// end ends the attempt as core's final transaction does: the status, the session cleared.
func (f *fixture) end(t *testing.T, id uuid.UUID, status string) {
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;`)
		if err == nil {
			_, err = tx.Exec(t.Context(), `UPDATE attestation SET status=$2, session=NULL WHERE id=$1`, id, status)
		}
		return err
	}))
}

func (f *fixture) stored(t *testing.T, id uuid.UUID) (map[string]json.RawMessage, string) {
	var raw []byte
	var status string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT session,status FROM attestation WHERE id=$1`, id).Scan(&raw, &status))
	var value map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &value))
	return value, status
}

func (f *fixture) files(t *testing.T) int {
	var n int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE name='signed.pdf'`).Scan(&n))
	return n
}

func TestTheRowStoreKeepsMemorysMeaningAcrossProcesses(t *testing.T) {
	f := newFixture(t)
	first, second := f.store(nil), f.store(nil)
	id, clientState := f.pending(t)
	gateway := first.New("corr-"+id.String(), "state-1", clientState, "B-T", time.Hour)
	first.Update(gateway, func() { gateway.Handle = []byte("handle") })
	value, _ := f.stored(t, id)
	parts := strings.Split(clientState, ".")
	require.JSONEq(t, `"`+parts[1]+`"`, string(value["previewFileId"]), "the preview of the client state")
	require.JSONEq(t, `"`+parts[2]+`"`, string(value["previewHash"]), "and its digest")
	var deadline time.Time
	require.NoError(t, json.Unmarshal(value["deadline"], &deadline))
	require.WithinDuration(t, gateway.ExpiresAt, deadline, time.Second, "the journey's deadline is the attempt's")
	require.NotContains(t, string(value["gateway"]), "ResultPDF\":\"", "no PDF bytes in the row")

	found, err := second.GetByState("state-1")
	require.NoError(t, err)
	handle, err := second.ConsumeForResume(found)
	require.NoError(t, err)
	require.Equal(t, []byte("handle"), handle)
	again, err := first.GetByState("state-1")
	require.ErrorIs(t, err, session.ErrNotFound, "a consumed state is gone")
	require.Nil(t, again)
	_, err = first.ConsumeForResume(gateway)
	require.ErrorIs(t, err, session.ErrResuming, "the state is claimed once across processes")

	second.SetState(found, "state-2")
	next, err := first.GetByState("state-2")
	require.NoError(t, err)
	f.end(t, id, "cancelled")
	_, err = first.ConsumeForResume(next)
	require.ErrorIs(t, err, session.ErrTerminal, "a state read before the attempt ended is never claimed after it")
	_, err = first.GetByState("state-2")
	require.ErrorIs(t, err, session.ErrNotFound)

	require.Panics(t, func() { first.New("corr-reused", "", clientState, "B-T", time.Hour) },
		"an attempt that is not a fresh pending row fails the request")
	_, err = first.ViewByID("corr-unknown")
	require.ErrorIs(t, err, session.ErrNotFound)

	_, clientState = f.pending(t)
	failed := first.New("corr-failed", "state-f", clientState, "B-T", time.Hour)
	first.Update(failed, func() { failed.Status, failed.Reason = session.StatusDeclined, "user_declined" })
	first.Finalize(failed)
	_, err = second.ConsumeForResume(failed)
	require.ErrorIs(t, err, session.ErrTerminal, "a terminal journey is not resumed")
	view, err := second.ViewByID("corr-failed")
	require.NoError(t, err)
	require.Equal(t, session.StatusDeclined, view.Status, "the failure and its scrub are stored")
	_, err = second.GetByState("state-f")
	require.ErrorIs(t, err, session.ErrNotFound, "Finalize consumed the state")
}

func TestAnUnfinishedJourneyPastItsExpiryReadsFailed(t *testing.T) {
	f := newFixture(t)
	store := f.store(nil)
	_, clientState := f.pending(t)
	gateway := store.New("corr-expiring", "state", clientState, "B-T", time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	view, err := store.ViewByID(gateway.CorrelationID)
	require.NoError(t, err)
	require.Equal(t, session.StatusFailed, view.Status)
	require.Equal(t, "session_expired", view.Reason)
	_, err = store.GetByState("state")
	require.ErrorIs(t, err, session.ErrNotFound)
}

// TestALateStartIsRefused: a start landing after its attempt's deadline, or on an attempt that has a journey, opens
// nothing.
func TestALateStartIsRefused(t *testing.T) {
	f := newFixture(t)
	store := f.store(nil)
	id, clientState := f.pendingUntil(t, time.Now().Add(-time.Second))
	require.Panics(t, func() { store.New("corr-late-start", "state", clientState, "B-T", time.Hour) })
	value, _ := f.stored(t, id)
	require.NotContains(t, value, "gateway", "the row keeps its deadline only")
}

// TestTheSDKHandleIsSealedAtRest: the stored handle, decoded from the JSON, is the sealed envelope (the key version
// first) and holds no plaintext; a second process with the same keys resumes it; a process with other keys, and the whole stored value moved
// to another row, do not.
func TestTheSDKHandleIsSealedAtRest(t *testing.T) {
	f := newFixture(t)
	store := f.store(nil)
	plain := []byte("%PDF-1.7 staged; token bearer-secret")
	id, clientState := f.pending(t)
	gateway := store.New("corr-sealed", "state-sealed", clientState, "B-T", time.Hour)
	store.Update(gateway, func() { gateway.Handle = plain })
	value, _ := f.stored(t, id)
	var stored struct{ Handle []byte }
	require.NoError(t, json.Unmarshal(value["gateway"], &stored))
	require.EqualValues(t, 1, stored.Handle[0], "the key version first")
	require.NotContains(t, string(stored.Handle), "%PDF")
	require.NotContains(t, string(stored.Handle), "bearer-secret")
	opened, err := secretbox.Open(testKeys(7).Keys, id, stored.Handle)
	require.NoError(t, err)
	require.Equal(t, plain, opened, "sealed under the attestation's id")

	second := f.store(nil)
	found, err := second.GetByState("state-sealed")
	require.NoError(t, err)
	handle, err := second.ConsumeForResume(found)
	require.NoError(t, err)
	require.Equal(t, plain, handle, "a second process resumes it")

	other := f.store(nil)
	other.Keys = testKeys(9)
	require.Panics(t, func() { _, _ = other.ViewByID("corr-sealed") }, "other keys do not open it")

	moved, _ := f.pending(t)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;`)
		var whole []byte
		if err == nil {
			err = tx.QueryRow(t.Context(), `SELECT session FROM attestation WHERE id=$1`, id).Scan(&whole)
		}
		if err == nil {
			_, err = tx.Exec(t.Context(), `UPDATE attestation SET session=NULL WHERE id=$1`, id)
		}
		if err == nil {
			_, err = tx.Exec(t.Context(), `UPDATE attestation SET session=$2 WHERE id=$1`, moved, whole)
		}
		return err
	}))
	require.Panics(t, func() { _, _ = store.ViewByID("corr-sealed") }, "the whole value moved to another row does not open there")
}

func TestCompletionStoresThePDFAndTheResultInOneWrite(t *testing.T) {
	f := newFixture(t)
	store := f.store(nil)
	id, clientState := f.pending(t)
	gateway := store.New("corr-complete", "state", clientState, "B-T", time.Hour)
	pdf := []byte("%PDF-1.7 signed " + uuid.NewString())
	store.Update(gateway, func() {
		gateway.Status, gateway.ResultPDF, gateway.Evidence = session.StatusCompleted, pdf, []byte("evidence")
	})
	store.Finalize(gateway)
	require.Equal(t, 1, f.files(t), "exactly one file row")
	value, status := f.stored(t, id)
	require.Equal(t, "pending", status, "the attempt stays pending until core's final transaction")
	var file uuid.UUID
	require.NoError(t, json.Unmarshal(value["resultFileId"], &file))
	var bucket, creator uuid.UUID
	var owner *uuid.UUID
	var attached string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT bucket_id,created_by,owner_entity_id,attachment_state FROM file WHERE id=$1`, file).Scan(&bucket, &creator, &owner, &attached))
	require.Equal(t, "never", attached, "a temporary until core attaches it")
	require.Equal(t, system, creator, "the issuer creates the signed PDF")
	require.Nil(t, owner, "no owner until core attaches it")
	view, err := store.ViewByID(gateway.CorrelationID)
	require.NoError(t, err)
	require.Equal(t, session.StatusCompleted, view.Status)
	require.Empty(t, view.ResultPDF, "the callback's view of an ended journey carries no PDF")

	failing := f.store(func(context.Context, string, string) error { return errors.New("storage put failed") })
	_, clientState = f.pending(t)
	broken := failing.New("corr-broken", "state-b", clientState, "B-T", time.Hour)
	require.Panics(t, func() {
		failing.Update(broken, func() { broken.Status, broken.ResultPDF = session.StatusCompleted, pdf })
	}, "a failed publication fails the request")
	view, err = store.ViewByID("corr-broken")
	require.NoError(t, err)
	require.Equal(t, session.StatusAuthorizing, view.Status, "a stored completed always has its PDF")
	require.Equal(t, 1, f.files(t))

	ended, clientState := f.pending(t)
	late := store.New("corr-late", "state-l", clientState, "B-T", time.Hour)
	f.end(t, ended, "expired")
	store.Update(late, func() { late.Status, late.ResultPDF = session.StatusCompleted, []byte("%PDF late") })
	require.Equal(t, 1, f.files(t), "an attempt that ended first keeps no file")

	// An attempt ending while the publication waits for its row: the publication writes the session first, so it waits before it
	// inserts its file, then matches no pending row and stores nothing.
	between, clientState := f.pending(t)
	racing := store.New("corr-between", "state-r", clientState, "B-T", time.Hour)
	ending, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = ending.Rollback(context.Background()) }() // a failure before its commit must not hold the row
	_, err = ending.Exec(t.Context(), `SET LOCAL session_replication_role=replica`)
	require.NoError(t, err)
	_, err = ending.Exec(t.Context(), `UPDATE attestation SET status='cancelled' WHERE id=$1`, between)
	require.NoError(t, err)
	published := make(chan struct{})
	go func() {
		defer close(published)
		store.Update(racing, func() { racing.Status, racing.ResultPDF = session.StatusCompleted, []byte("%PDF between") })
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
 AND wait_event_type='Lock' AND query LIKE '-- name: PublishSigningSession%')`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the publication waits to write the session")
	require.NoError(t, ending.Commit(t.Context()))
	<-published
	require.Equal(t, 1, f.files(t), "an attempt that ended while it waited keeps no file")
}
