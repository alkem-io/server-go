package postgres_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestReplicationLedgerClaimsRepairsAndReports covers the ledger side: a
// process that dies mid-copy leaves its attempt recorded and the row pending; a target added later gets rows for existing
// committed blobs; a row backs off between attempts and is terminal after its eighth; an open circuit leaves a used count
// unchanged; lag and terminal rows are counted per target.
func TestReplicationLedgerClaimsRepairsAndReports(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('first','fs','/first',1)`)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("ledger " + uuid.NewString()))
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,7,true)`, hash[:], postgres.BlobNameForTest("ledger"))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'first','present')`, hash[:])
	require.NoError(t, err)

	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('later','fs','/later',2)`)
	require.NoError(t, err)
	repaired, err := store.RepairReplicaGaps(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), repaired, "the target added later gets a row for the existing committed blob")
	candidates, err := store.ReplicaCandidates(ctx, app.ReplicaSelection{Limit: 10})
	require.NoError(t, err)
	require.Equal(t, []app.ReplicaCandidate{{Hash: hash, Target: "later"}}, candidates)

	dying, die := context.WithCancel(ctx)
	_, err = store.ReplicateBlob(dying, candidates[0], func(ctx context.Context, work app.BlobReplication) error {
		require.Equal(t, int32(1), work.Attempt)
		require.NoError(t, work.StartPut(ctx), "the attempt is committed when the put starts")
		die()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	var state string
	var attempts int32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='later'`, hash[:]).Scan(&state, &attempts))
	require.Equal(t, "pending", state)
	require.Equal(t, int32(1), attempts, "a put that started and never finished still used its attempt")

	states, err := store.ReplicaStates(ctx)
	require.NoError(t, err)
	require.Equal(t, "later", states[1].Target)
	require.Equal(t, int64(1), states[1].Pending, "the unfinished row is lag")
	present, err := store.ReplicateBlob(ctx, candidates[0], func(context.Context, app.BlobReplication) error {
		t.Error("a row inside its backoff is not claimed")
		return nil
	})
	require.NoError(t, err)
	require.False(t, present)

	stepPastBackoff := func() {
		t.Helper()
		_, err := pool.Exec(t.Context(), `UPDATE blob_replica SET updated_at=now()-interval '1 day' WHERE content_hash=$1 AND target='later'`, hash[:])
		require.NoError(t, err)
	}
	for attempt := int32(2); attempt <= app.ReplicaTerminalAttempts; attempt++ {
		stepPastBackoff()
		present, err = store.ReplicateBlob(ctx, candidates[0], func(ctx context.Context, work app.BlobReplication) error {
			require.Equal(t, attempt, work.Attempt)
			require.NoError(t, work.StartPut(ctx))
			return errors.New("target refuses the put")
		})
		require.NoError(t, err, "a failed copy is recorded, not returned")
		require.False(t, present)
	}
	stepPastBackoff()
	present, err = store.ReplicateBlob(ctx, candidates[0], func(context.Context, app.BlobReplication) error {
		t.Error("a row that used its eighth attempt is terminal and never claimed again")
		return nil
	})
	require.NoError(t, err)
	require.False(t, present)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='later'`, hash[:]).Scan(&state, &attempts))
	require.Equal(t, "failed", state)
	require.Equal(t, int32(app.ReplicaTerminalAttempts), attempts)
	states, err = store.ReplicaStates(ctx)
	require.NoError(t, err)
	require.Equal(t, []app.ReplicaTargetState{{Target: "first"}, {Target: "later", Terminal: 1}}, states)

	// An open circuit starts no put: a due row with attempts already used keeps its count through a whole pass.
	other := sha256.Sum256([]byte("ledger other " + uuid.NewString()))
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,7,true)`, other[:], postgres.BlobNameForTest("ledger other"))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state,attempts,updated_at) VALUES($1,'first','present',0,now()),($1,'later','failed',3,now()-interval '1 day')`, other[:])
	require.NoError(t, err)
	circuit := app.NewCircuitBreaker(1, time.Hour)
	circuit.Record("later", false)
	copied, err := (&app.FileReplicationService{Repository: store, Circuit: circuit, Logger: zap.NewNop()}).Replicate(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, copied)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='later'`, other[:]).Scan(&state, &attempts))
	require.Equal(t, "failed", state)
	require.Equal(t, int32(3), attempts, "an open circuit leaves the count unchanged; a reset fails the proof")
}

func TestReplicaGapRepairKeepsTargetOrderAcrossWindows(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint,priority,enabled) VALUES
 ('alpha','fs','/alpha',2,true),('zulu','fs','/zulu',1,true),('disabled','fs','/disabled',0,false);
 INSERT INTO blob(content_hash,name,size,committed)
 SELECT decode(lpad(to_hex(n),64,'0'),'hex'),'window-'||n,1,n<>1001 FROM generate_series(1,1100) n;
 INSERT INTO blob_replica(content_hash,target,state)
 SELECT content_hash,'alpha','present' FROM blob ORDER BY content_hash LIMIT 900;
 INSERT INTO blob_replica(content_hash,target,state,attempts)
 SELECT content_hash,'zulu','failed',8 FROM blob WHERE NOT committed`)
	require.NoError(t, err)

	for pass, want := range []int64{1000, 298, 0} {
		repaired, err := store.RepairReplicaGaps(ctx)
		require.NoError(t, err)
		require.Equal(t, want, repaired, "pass %d", pass+1)
		states, err := store.ReplicaStates(ctx)
		require.NoError(t, err)
		require.Len(t, states, 2)
		require.Equal(t, "alpha", states[0].Target)
		require.Equal(t, int64(199), states[0].Pending, "the first name gets its gaps from both windows")
		require.Equal(t, "zulu", states[1].Target)
		wantZulu := int64(1099)
		if pass == 0 {
			wantZulu = 801
		}
		require.Equal(t, wantZulu, states[1].Pending)
		require.Zero(t, states[1].Terminal, "outstanding rows for uncommitted blobs are absent from the report")
	}
	var ignored int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM blob_replica r JOIN blob b USING(content_hash)
 WHERE r.target='disabled' OR NOT b.committed AND r.target='alpha'`).Scan(&ignored))
	require.Zero(t, ignored)
}

// TestReplicaStartedTwiceIsHarmless: with no claim lock, a row a slow worker started and that became due again
// is started by a second worker too; the second confirms it, the slow one then finds the row no longer due and begins no put,
// and neither reports an error.
func TestReplicaStartedTwiceIsHarmless(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('first','fs','/first',1),('second','fs','/second',2)`)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("twice " + uuid.NewString()))
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,5,true)`, hash[:], postgres.BlobNameForTest("twice"))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'first','present'),($1,'second','pending')`, hash[:])
	require.NoError(t, err)
	candidate := app.ReplicaCandidate{Hash: hash, Target: "second"}

	entered, release, slow := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		present, err := store.ReplicateBlob(ctx, candidate, func(ctx context.Context, work app.BlobReplication) error {
			close(entered)
			<-release
			return work.StartPut(ctx)
		})
		if err == nil && present {
			err = errors.New("the slow worker put a row another worker had already confirmed")
		}
		slow <- err
	}()
	<-entered
	_, err = pool.Exec(t.Context(), `UPDATE blob_replica SET updated_at=now()-interval '1 hour' WHERE content_hash=$1 AND target='second'`, hash[:])
	require.NoError(t, err)
	present, err := store.ReplicateBlob(ctx, candidate, func(ctx context.Context, work app.BlobReplication) error { return work.StartPut(ctx) })
	require.NoError(t, err)
	require.True(t, present, "the second worker starts and confirms the row the slow one still copies")
	close(release)
	require.NoError(t, <-slow)
	var state string
	var attempts int32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='second'`, hash[:]).Scan(&state, &attempts))
	require.Equal(t, "present", state)
	require.Equal(t, int32(1), attempts, "only the put that started used an attempt")
}

// TestAnOlderReplicaFailureNeverUndoesANewerSuccess: a slow worker whose copy fails after another worker confirmed the row leaves
// it present; a source that cannot be read uses no attempt.
func TestAnOlderReplicaFailureNeverUndoesANewerSuccess(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('first','fs','/first',1),('second','fs','/second',2)`)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("older failure " + uuid.NewString()))
	_, err = pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,5,true)`, hash[:], postgres.BlobNameForTest("older failure"))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'first','present'),($1,'second','pending')`, hash[:])
	require.NoError(t, err)
	candidate := app.ReplicaCandidate{Hash: hash, Target: "second"}
	state := func() (string, int32) {
		var state string
		var attempts int32
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='second'`, hash[:]).Scan(&state, &attempts))
		return state, attempts
	}

	_, err = store.ReplicateBlob(ctx, candidate, func(context.Context, app.BlobReplication) error { return app.ErrReplicaSource })
	require.NoError(t, err)
	failed, attempts := state()
	require.Equal(t, "failed", failed)
	require.Zero(t, attempts, "a source that cannot be read starts no put and uses no attempt")
	_, err = pool.Exec(t.Context(), `UPDATE blob_replica SET updated_at=now()-interval '1 hour' WHERE content_hash=$1 AND target='second'`, hash[:])
	require.NoError(t, err)

	entered, release, slow := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := store.ReplicateBlob(ctx, candidate, func(context.Context, app.BlobReplication) error {
			close(entered)
			<-release
			return errors.New("the slow put failed")
		})
		slow <- err
	}()
	<-entered
	_, err = pool.Exec(t.Context(), `UPDATE blob_replica SET updated_at=now()-interval '1 hour' WHERE content_hash=$1 AND target='second'`, hash[:])
	require.NoError(t, err)
	present, err := store.ReplicateBlob(ctx, candidate, func(ctx context.Context, work app.BlobReplication) error { return work.StartPut(ctx) })
	require.NoError(t, err)
	require.True(t, present)
	close(release)
	require.NoError(t, <-slow)
	final, attempts := state()
	require.Equal(t, "present", final, "the older failure leaves the newer confirmation")
	require.Equal(t, int32(1), attempts)
}

// TestAReplicaThatStoppedBeingDueStartsNoPut: a worker whose row stopped being due between its start and its put (another worker
// confirmed it, or a purge was requested for the blob) records no attempt and begins no put.
func TestAReplicaThatStoppedBeingDueStartsNoPut(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('first','fs','/first',1),('second','fs','/second',2)`)
	require.NoError(t, err)
	for _, tc := range []struct{ name, meanwhile, state string }{
		{"confirmed by another worker", `UPDATE blob_replica SET state='present' WHERE content_hash=$1 AND target='second'`, "present"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := sha256.Sum256([]byte("not due " + uuid.NewString()))
			_, err := pool.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,5,true)`, hash[:], postgres.BlobNameForTest(tc.name+uuid.NewString()))
			require.NoError(t, err)
			_, err = pool.Exec(t.Context(), `INSERT INTO blob_replica(content_hash,target,state) VALUES($1,'first','present'),($1,'second','pending')`, hash[:])
			require.NoError(t, err)
			put := false
			present, err := store.ReplicateBlob(ctx, app.ReplicaCandidate{Hash: hash, Target: "second"}, func(ctx context.Context, work app.BlobReplication) error {
				_, err := pool.Exec(t.Context(), tc.meanwhile, hash[:])
				require.NoError(t, err)
				if err := work.StartPut(ctx); err != nil {
					return err
				}
				put = true
				return nil
			})
			require.NoError(t, err)
			require.False(t, present)
			require.False(t, put, "no put begins once the row is no longer due")
			var state string
			var attempts int32
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='second'`, hash[:]).Scan(&state, &attempts))
			require.Equal(t, tc.state, state)
			require.Zero(t, attempts)
		})
	}
}
