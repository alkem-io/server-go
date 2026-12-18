package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The native evaluator is linear in its demands and stops on cancel, between demands and inside one demand's own loop.
// On develop 5ed37d1f5 one call over 165,932 pairs compared every decoded demand with every earlier one before its
// first verdict, with no interrupt check, and its backends ran 13-15 minutes after the cancel.
// The inputs are synthetic and sized on purpose (a growth witness) and go to the native entry directly, the way
// authz_evaluate_bound passes them. Each cancel is sent only once the call holds the kernel's lock on entity, which the
// kernel takes when it reads the subject, after decoding the demands and before the subject's mask and the demand
// loop; so the cancel lands inside the kernel, never in the argument handling before it.
func TestNativeEvaluatorIsLinearAndStopsOnCancel(t *testing.T) {
	// Serial: it bounds a kernel call by wall time and holds two million rows in one backend.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	session, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer session.Release()
	tx, err := session.Begin(ctx)
	require.NoError(t, err)
	actor := witnessUser(t, ctx, tx, "Bounds")
	require.NoError(t, tx.Commit(ctx))
	// distinct demands over absent targets: each is decided by one keyed probe, so a call's cost is its decoding and its
	// per-demand loop (the quadratic decoding alone took 38 s at 300,000 here); and the same subject masked to
	// 2,000,000 resources, which the kernel reads into a set before its first demand
	_, err = session.Exec(ctx, `CREATE TEMP TABLE bounds_witness AS SELECT s AS subject,
 ROW(s.actor, s.live, s.audiences, ROW(false, '{READ}'::public.authz_privilege[],
  ARRAY(SELECT gen_random_uuid() FROM generate_series(1,2000000)), NULL)::public.authz_delegation_mask)::public.authz_subject AS masked,
 ARRAY(SELECT ROW(gen_random_uuid(),p)::public.authz_demand FROM generate_series(1,150000),
  unnest('{READ,READ_META}'::public.authz_privilege[]) p) AS demands,
 ARRAY(SELECT ROW(gen_random_uuid(),p)::public.authz_demand FROM generate_series(1,600000),
  unnest('{READ,READ_META}'::public.authz_privilege[]) p) AS many
 FROM public.authz_subject_of($1,$1) s`, actor)
	require.NoError(t, err)

	var whole time.Duration
	linear := t.Run("one call is linear in its demands", func(t *testing.T) {
		started := time.Now()
		var decided int64
		require.NoError(t, session.QueryRow(ctx, `SELECT count(*) FROM bounds_witness w,
 public.authz_native_check(w.subject,w.demands,false)`).Scan(&decided))
		whole = time.Since(started)
		require.EqualValues(t, 300000, decided)
		require.Less(t, whole, 15*time.Second)
	})
	if !linear {
		t.Fatal("the cancel witnesses are bounded by a linear call")
	}
	t.Run("a cancel stops a call of many demands between them", func(t *testing.T) {
		// after the lock, 1,200,000 demands remain: four times the work of the whole call above, which bounds the stop
		cancelInsideKernel(t, ctx, pool, session, whole,
			`SELECT count(*) FROM bounds_witness w, public.authz_native_check(w.subject,w.many,false)`)
	})
	t.Run("a cancel stops one demand inside its subject's mask", func(t *testing.T) {
		// one demand: after the lock the kernel reads the 2,000,000 masked resources before deciding anything, so the
		// stop comes from the mask's own loop
		started := time.Now()
		_, err := session.Exec(ctx, `SELECT count(*) FROM bounds_witness w,
 public.authz_native_check(w.masked,ARRAY[ROW((w.subject).actor,'READ')::public.authz_demand],false)`)
		require.NoError(t, err)
		masked := time.Since(started)
		t.Logf("one masked demand, uncapped: %s", masked)
		cancelInsideKernel(t, ctx, pool, session, masked/4,
			`SELECT count(*) FROM bounds_witness w,
 public.authz_native_check(w.masked,ARRAY[ROW((w.subject).actor,'READ')::public.authz_demand],false)`)
	})
}

// cancelInsideKernel runs query on session, cancels it from another connection once the session holds the kernel's
// lock on entity, and requires the call to end with 57014 within bound of the cancel. A call that ends before the
// cancel had nothing to stop.
func cancelInsideKernel(t *testing.T, ctx context.Context, pool *pgxpool.Pool, session *pgxpool.Conn, bound time.Duration, query string) {
	t.Helper()
	pid := session.Conn().PgConn().PID()
	done := make(chan error, 1)
	go func() {
		_, err := session.Exec(ctx, query)
		done <- err
	}()
	for inside := false; !inside; {
		select {
		case err := <-done:
			require.NoError(t, err)
			t.Log("the call ended before the kernel was seen: nothing to cancel")
			return
		default:
		}
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
 WHERE pid = $1 AND relation = 'public.entity'::regclass)`, pid).Scan(&inside))
	}
	var sent bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_cancel_backend($1)`, pid).Scan(&sent))
	cancelled := time.Now()
	err := <-done
	stopped := time.Since(cancelled)
	if err == nil {
		t.Log("the call ended before the cancel reached it")
		return
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "57014", pgErr.Code)
	t.Logf("stopped %s after the cancel (bound %s)", stopped, bound)
	require.Less(t, stopped, bound)
}

func TestNativeCredentialRangeReadsNoRowTwice(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	subject := witnessUser(t, ctx, tx, "Ranged")
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `CREATE TEMP TABLE ranged ON COMMIT DROP AS SELECT uuidv7() AS id, g FROM generate_series(1,6) g`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) SELECT id,'organization',platform_id(),$1 FROM ranged`, subject)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 SELECT $1,id,'admin','user','organization' FROM ranged WHERE g <= 2`, subject)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = origin`)
	require.NoError(t, err)
	read := func(order string) (allowed, rows int64) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE allowed) FROM public.authz_native_check(
 public.authz_subject_of($1,$1), ARRAY(SELECT ROW(id,'UPDATE')::public.authz_demand FROM ranged ORDER BY `+order+`), false)`,
			subject).Scan(&allowed))
		require.NoError(t, tx.QueryRow(ctx, `SELECT rows_read FROM public.authz_native_stats() WHERE input = 'credential'`).Scan(&rows))
		return allowed, rows
	}
	heldFirst, heldFirstRows := read(`g`)
	heldLater, heldLaterRows := read(`(g + 2) % 6`)
	require.EqualValues(t, 2, heldFirst)
	require.EqualValues(t, 2, heldLater)
	require.EqualValues(t, 2, heldFirstRows)
	require.EqualValues(t, 2, heldLaterRows)
}

// A call over many targets keeps live index scans and reads a role's credentials in one array-keyed range: it answers
// exactly what the same demands answer one by one.
func TestNativeBatchAnswersAsSingleDemands(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	subject := witnessUser(t, ctx, tx, "Batch")
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `CREATE TABLE batch_witness AS SELECT uuidv7() AS id, g FROM generate_series(1,40) g`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) SELECT id,'organization',platform_id(),$1 FROM batch_witness`, subject)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 SELECT $1,id,'admin','user','organization' FROM batch_witness WHERE g % 3 = 0`, subject)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	const demands = `ARRAY(SELECT ROW(id,p)::public.authz_demand FROM batch_witness,
 unnest('{READ,UPDATE,DELETE}'::public.authz_privilege[]) p ORDER BY g, p)`
	const batch = `SELECT array_agg(allowed ORDER BY ord) FROM public.authz_native_check(
 $1::text::public.authz_subject, ` + demands + `, false) WITH ORDINALITY r(target,privilege,allowed,proofs,ord)`
	var record string // resolved on an ordinary connection, so the refusal below is the check's own
	require.NoError(t, pool.QueryRow(ctx, `SELECT public.authz_subject_of($1,$1)::text`, subject).Scan(&record))
	var batched, single []bool
	require.NoError(t, pool.QueryRow(ctx, batch, record).Scan(&batched))
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg((SELECT allowed FROM public.authz_native_check(public.authz_subject_of($1,$1),
 ARRAY[ROW(u.target,u.privilege)::public.authz_demand], false)) ORDER BY u.ord)
 FROM unnest(`+demands+`) WITH ORDINALITY u(target,privilege,ord)`, subject).Scan(&single))
	require.Len(t, batched, 120)
	require.Equal(t, single, batched)
}

func witnessUser(t *testing.T, ctx context.Context, tx pgx.Tx, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (v->>'user_id')::uuid
 FROM (SELECT create_user_graph(NULL,$1,$2,'Witness',$2||' witness') AS v) fixture`, uuid.NewString()+"@example.test", name).Scan(&id))
	return id
}
