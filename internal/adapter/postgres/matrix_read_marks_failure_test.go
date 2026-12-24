package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixReadMarkerBindingsRefuseIncompleteDeclarations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	viewer, _, _ := creationTestActors(t, pool)
	actor := conversationCreateActor(ctx, viewer)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	_, bindings, err := store.MatrixReadMarks(actor)
	require.NoError(t, err)
	require.Len(t, bindings, 3)
	kind := bindings["m.read.private"]
	var original json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT options FROM attribute_type WHERE id=$1`, kind).Scan(&original))
	for _, field := range []string{"channel", "state", "retry"} {
		t.Run(field, func(t *testing.T) {
			tag, err := pool.Exec(ctx, `UPDATE attribute_type SET options=$2::jsonb-$3::text WHERE id=$1`, kind, original, field)
			require.NoError(t, err)
			require.EqualValues(t, 1, tag.RowsAffected())
			controls, declared, err := store.MatrixReadMarks(actor)
			require.ErrorIs(t, err, domain.ErrKindUnbound)
			require.Nil(t, controls)
			require.Nil(t, declared, "a partially migrated marker set cannot bind a partial HTTP service")
		})
	}
}

func TestMatrixReadMarkerWriteRollsBackWhenTheSecondStatementIsCanceled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	author, viewer, _ := creationTestActors(t, pool)
	authorCtx, viewerCtx := conversationCreateActor(ctx, author), conversationCreateActor(ctx, viewer)
	request, cancel := context.WithCancel(viewerCtx)
	defer cancel()
	trace := &matrixSecondMarkerCancel{cancel: cancel}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(authorCtx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{viewer}})
	require.NoError(t, err)
	texts := make([]uuid.UUID, 4)
	for i := range texts {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"target","refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, i+1, author).Scan(&texts[i]))
	}
	target := texts[0]
	controls, kinds, err := store.MatrixReadMarks(viewerCtx)
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}
	fully := app.MessageWrite{ScopeID: room, KindID: kinds["m.fully_read"], RelationID: &target,
		Payload: json.RawMessage(`{"refs":{"actors":[],"subjects":[]}}`)}
	receipt := app.MessageWrite{ScopeID: room, KindID: kinds["m.read"], RelationID: &target,
		Payload: json.RawMessage(`{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`)}

	foreignKind := receipt
	foreignKind.KindID = uuid.New()
	_, err = service.QueueState(viewerCtx, []app.MessageWrite{fully, foreignKind})
	require.ErrorIs(t, err, domain.ErrInvalid)
	wrongThread := receipt
	wrongThread.Payload = json.RawMessage(`{"category":"root:invalid","refs":{"actors":[],"subjects":[]}}`)
	_, err = service.QueueState(viewerCtx, []app.MessageWrite{fully, wrongThread})
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Zero(t, trace.calls.Load(), "an invalid later control must be refused before the first write")

	results, err := service.QueueState(request, []app.MessageWrite{fully, receipt})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, results)
	require.EqualValues(t, 2, trace.calls.Load())
	markers, err := store.ReadMatrixRoomMarkers(viewerCtx, []uuid.UUID{room}, nil, false)
	require.NoError(t, err)
	require.Empty(t, markers, "the first valid statement must be rolled back with the second")

	results, err = service.QueueState(viewerCtx, []app.MessageWrite{fully, receipt})
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, app.MessageInserted, results[0].Outcome)
	require.Equal(t, app.MessageInserted, results[1].Outcome)

	receipt.KindID = kinds["m.read.private"]
	t.Run("concurrent tabs replay one private receipt", func(t *testing.T) {
		assertConcurrentMatrixReceipts(t, pool, viewer, receipt, receipt, app.MessageUnchanged)
	})
	t.Run("a second tab on a newer target waits, then moves the receipt", func(t *testing.T) {
		first, second := receipt, receipt
		first.RelationID, second.RelationID = &texts[1], &texts[2]
		assertConcurrentMatrixReceipts(t, pool, viewer, first, second, app.MessageInserted)
	})
	t.Run("a second tab on an older target waits, then leaves the newer receipt", func(t *testing.T) {
		first, second := receipt, receipt
		first.RelationID, second.RelationID = &texts[3], &texts[1]
		assertConcurrentMatrixReceipts(t, pool, viewer, first, second, app.MessageUnchanged)
	})
}

type matrixSecondMarkerCancel struct {
	SQLTracer
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (tr *matrixSecondMarkerCancel) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == "WriteMatrixReadMarker" && tr.calls.Add(1) == 2 {
		tr.cancel()
	}
	return tr.SQLTracer.TraceQueryStart(ctx, conn, data)
}

// The second tab writes the same private receipt key while the first holds it uncommitted. It waits for the first, then
// moves the row only when its target is newer.
func assertConcurrentMatrixReceipts(t *testing.T, pool *pgxpool.Pool, viewer uuid.UUID, first, second app.MessageWrite,
	outcome app.MessageWriteOutcome,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	trace := &matrixReceiptRaceTrace{committing: make(chan uint32, 1), checking: make(chan uint32, 1), release: make(chan struct{})}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	controls, _, err := store.MatrixReadMarks(conversationCreateActor(ctx, viewer))
	require.NoError(t, err)
	service := app.NativeMessageService{Controls: controls}

	type result struct {
		writes []app.MessageWriteResult
		err    error
	}
	firstDone, secondDone := make(chan result, 1), make(chan result, 1)
	write := func(receipt app.MessageWrite, dst chan<- result) {
		writes, err := service.QueueState(conversationCreateActor(ctx, viewer), []app.MessageWrite{receipt})
		dst <- result{writes: writes, err: err}
	}
	go write(first, firstDone)
	var owner, contender uint32
	select {
	case owner = <-trace.committing:
	case <-ctx.Done():
		t.Fatal("first tab never reached commit")
	}
	go write(second, secondDone)
	select {
	case contender = <-trace.checking:
	case <-ctx.Done():
		t.Fatal("second tab never reached the same receipt insert")
	}
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT $1::int=ANY(pg_blocking_pids($2::int))`, owner, contender).Scan(&waiting)
		return err == nil && waiting
	}, 4*time.Second, 10*time.Millisecond, "the second insert must see the first writer's uncommitted key")
	close(trace.release)

	committed, contended := <-firstDone, <-secondDone
	require.NoError(t, committed.err)
	require.NoError(t, contended.err)
	require.Len(t, committed.writes, 1)
	require.Len(t, contended.writes, 1)
	require.Equal(t, app.MessageInserted, committed.writes[0].Outcome)
	require.Equal(t, outcome, contended.writes[0].Outcome)

	want := *first.RelationID
	if outcome == app.MessageInserted {
		want = *second.RelationID
	}
	var rows int
	var current uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int, (array_agg(target_id))[1] FROM read_marker
 WHERE room_id=$1 AND reader_id=$2 AND kind='private_receipt'`, first.ScopeID, viewer).Scan(&rows, &current))
	require.Equal(t, 1, rows, "the key keeps one row")
	require.Equal(t, want, current)
}

type matrixReceiptRaceTrace struct {
	SQLTracer
	started              atomic.Int32
	committing, checking chan uint32
	release              chan struct{}
}

func (tr *matrixReceiptRaceTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == "WriteMatrixReadMarker" && tr.started.Add(1) == 2 {
		tr.checking <- conn.PgConn().PID()
	}
	if strings.EqualFold(data.SQL, "commit") && tr.started.Load() == 1 {
		tr.committing <- conn.PgConn().PID()
		select {
		case <-tr.release:
		case <-ctx.Done():
		}
	}
	return tr.SQLTracer.TraceQueryStart(ctx, conn, data)
}
