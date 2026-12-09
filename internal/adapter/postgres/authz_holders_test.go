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

// The holders of a privilege on one entity (public.authz_holders, the application's one entry) are the actors whose
// forward verdict allows it through a credential, and the call reads only the target's chain and its holders. An organization is the target: its grants name credentials on the
// organization itself, so its holders are the test's own actors.
type holderWitness struct {
	pool   *pgxpool.Pool
	target uuid.UUID
	owner  uuid.UUID
	admin  uuid.UUID
	other  uuid.UUID
}

func newHolderWitness(t *testing.T, ctx context.Context) holderWitness {
	t.Helper()
	w := holderWitness{pool: testkit.RegistryDatabase(t), target: uuid.Must(uuid.NewV7())}
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	defer func() { _ = tx.Rollback(context.Background()) }()
	w.owner, w.admin, w.other = witnessUser(t, ctx, tx, "Owner"), witnessUser(t, ctx, tx, "Admin"), witnessUser(t, ctx, tx, "Other")
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES ($1,'organization',platform_id(),$2)`, w.target, w.owner)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) VALUES ($1,$3,'owner','user','organization'),($2,$3,'admin','user','organization')`, w.owner, w.admin, w.target)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return w
}

const featureHolders = `SELECT actor FROM public.authz_holders(ARRAY[platform_id()],'{ACCESS_VIRTUAL_ASSISTANT}','{held}')`

const holderPrivileges = `'{UPDATE,DELETE,GRANT}'::public.authz_privilege[]`

type holderPair struct {
	actor     uuid.UUID
	privilege string
}

// bound begins a transaction acting as w.other: every holders call needs a bound acting identity
func (w holderWitness) bound(t *testing.T, ctx context.Context, q interface {
	Begin(context.Context) (pgx.Tx, error)
}) pgx.Tx {
	t.Helper()
	tx, err := q.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, w.other.String())
	require.NoError(t, err)
	return tx
}

func (w holderWitness) holders(t *testing.T, ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) map[holderPair]bool {
	t.Helper()
	rows, err := q.Query(ctx, `SELECT actor,privilege::text FROM public.authz_holders(ARRAY[$1::uuid],`+holderPrivileges+`,'{held}')`, w.target)
	require.NoError(t, err)
	defer rows.Close()
	out := map[holderPair]bool{}
	for rows.Next() {
		var p holderPair
		require.NoError(t, rows.Scan(&p.actor, &p.privilege))
		require.False(t, out[p], "a pair is returned once")
		out[p] = true
	}
	require.NoError(t, rows.Err())
	return out
}

func TestHoldersAreForwardVerdictsThroughCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	// two virtual contributors administer the target, one ready and one disabled (lifecycle agent: disabled is not a
	// principal state): the disabled one is no live actor and holds nothing
	ready, disabled := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	setup, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = setup.Rollback(context.Background()) })
	_, err = setup.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = setup.Exec(ctx, `WITH v(id,status) AS (VALUES ($1::uuid,'ready'),($2::uuid,'disabled')),
  e AS (INSERT INTO entity(id,entity_type,parent_id,created_by) SELECT id,'virtual_contributor',platform_id(),$4::uuid FROM v),
  g AS (INSERT INTO agent(id,entity_type,kind,status,listed,discovery_scope) SELECT id,'virtual_contributor','vc',status,false,'public' FROM v)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT id,$3::uuid,'admin','virtual_contributor','organization' FROM v`, ready, disabled, w.target, w.owner)
	require.NoError(t, err)
	require.NoError(t, setup.Commit(ctx))
	var readyLive, disabledLive bool
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT (SELECT live FROM public.authz_subject_row($1)),(SELECT live FROM public.authz_subject_row($2))`,
		ready, disabled).Scan(&readyLive, &disabledLive))
	require.True(t, readyLive)
	require.False(t, disabledLive)
	tx := w.bound(t, ctx, w.pool)
	defer func() { _ = tx.Rollback(context.Background()) }()
	held := w.holders(t, ctx, tx)
	actors := map[uuid.UUID]bool{w.owner: true, w.admin: true, w.other: true, ready: true, disabled: true}
	for p := range held {
		actors[p.actor] = true
	}
	// the forward verdict of every actor involved, as itself and without audiences (no organization grant here names
	// an identity), on the same pairs
	forward := map[holderPair]bool{}
	allowed := func(actor uuid.UUID) {
		rows, err := w.pool.Query(ctx, `SELECT r.privilege::text FROM public.authz_subject_row($1) s,
 public.authz_native_check(ROW(s.actor,s.live,'{}',NULL)::public.authz_subject,
  ARRAY(SELECT ROW($2::uuid,p)::public.authz_demand FROM unnest(`+holderPrivileges+`) p), false) r
 WHERE s.live AND r.allowed`, actor, w.target)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			p := holderPair{actor: actor}
			require.NoError(t, rows.Scan(&p.privilege))
			forward[p] = true
		}
		require.NoError(t, rows.Err())
	}
	for actor := range actors {
		allowed(actor)
	}
	require.Equal(t, forward, held)
	require.True(t, held[holderPair{w.owner, "UPDATE"}] && held[holderPair{w.admin, "UPDATE"}] && held[holderPair{ready, "UPDATE"}])
	for p := range held {
		require.NotEqual(t, w.other, p.actor)
		require.NotEqual(t, disabled, p.actor, "a disabled credential holder holds nothing")
	}
}

func TestHoldersRefuseWhatWouldBeEveryActorOfAType(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	for _, c := range []struct {
		classes, privileges, code string
	}{
		{`'{audience}'`, holderPrivileges, "0A000"},
		{`'{held,audience}'`, holderPrivileges, "0A000"},
		{`'{}'`, holderPrivileges, "22023"},
		{`'{held,NULL}'`, holderPrivileges, "22023"},
		{`NULL`, holderPrivileges, "22023"},
		{`'{held}'`, `NULL::public.authz_privilege[]`, "22023"},
		{`'{held}'`, `'{}'::public.authz_privilege[]`, "22023"},
		{`'{held}'`, `'{UPDATE,NULL}'::public.authz_privilege[]`, "22023"},
	} {
		tx := w.bound(t, ctx, w.pool)
		_, err := tx.Exec(ctx, `SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],`+c.privileges+`,`+c.classes+`::public.authz_subject_match[])`, w.target)
		_ = tx.Rollback(context.Background())
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused, c.classes+" "+c.privileges)
		require.Equal(t, c.code, refused.Code, c.classes+" "+c.privileges)
	}
	// A top-level inherit-mode space grants READ to any guest identity, whose holders cannot be enumerated.
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var space uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Public space',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "public-"+uuid.NewString(), w.owner).Scan(&space))
	require.NoError(t, tx.Commit(ctx))
	for _, classes := range []string{`'{identity}'`, `'{held,identity}'`} {
		tx := w.bound(t, ctx, w.pool)
		_, err := tx.Exec(ctx, `SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],'{READ}',`+classes+`::public.authz_subject_match[])`, space)
		_ = tx.Rollback(context.Background())
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused, classes)
		require.Equal(t, "0A000", refused.Code, classes)
		require.Contains(t, refused.Message, "names no entity", classes)
	}
	tx = w.bound(t, ctx, w.pool)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var holders int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],'{READ}','{held}')`, space).Scan(&holders))
	require.Positive(t, holders, "the held class alone answers: the space's own credential holders")
}

// The entry checks the caller's bound acting identity itself (public.authz_bound_identity): unbound, nothing is answered.
func TestHoldersNeedTheBoundIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	var publicExecute bool
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM pg_proc p CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) acl
 WHERE p.oid='public.authz_holders(uuid[],public.authz_privilege[],public.authz_subject_match[],uuid[])'::regprocedure
 AND acl.grantee=0 AND acl.privilege_type='EXECUTE')`).Scan(&publicExecute))
	require.False(t, publicExecute)
	// unbound, the identity is refused before any input is looked at: valid or null arguments alike
	for _, call := range []string{
		`SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],` + holderPrivileges + `,'{held}')`,
		`SELECT count(*) FROM public.authz_holders(NULL,NULL,NULL) WHERE $1::uuid IS NOT NULL`,
	} {
		_, err := w.pool.Exec(ctx, call, w.target)
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused, call)
		require.Equal(t, "AKZ01", refused.Code, call)
	}
	tx := w.bound(t, ctx, w.pool)
	defer func() { _ = tx.Rollback(context.Background()) }()
	require.NotEmpty(t, w.holders(t, ctx, tx))
}

func TestHoldersAnswerEachAskedPrivilegeOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	tx := w.bound(t, ctx, w.pool)
	defer func() { _ = tx.Rollback(context.Background()) }()
	twice := map[holderPair]bool{}
	rows, err := tx.Query(ctx, `SELECT actor,privilege::text FROM public.authz_holders(ARRAY[$1::uuid],
 '{UPDATE,DELETE,UPDATE,DELETE}'::public.authz_privilege[],'{held}')`, w.target)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var p holderPair
		require.NoError(t, rows.Scan(&p.actor, &p.privilege))
		require.False(t, twice[p], "an asked privilege twice returns its pair once")
		twice[p] = true
	}
	require.NoError(t, rows.Err())
	once := w.holders(t, ctx, tx)
	for p := range once {
		if p.privilege == "GRANT" {
			delete(once, p)
		}
	}
	require.Equal(t, once, twice)
}

// A held criterion whose path takes a forward credential step (READ_USER_PII through member_space and associate_org on a
// user) reads every credential of that role its actor holds: the holders call refuses it rather than read data outside
// the question.
func TestHoldersTargetSetMatchesSingletons(t *testing.T) {
	ctx := t.Context()
	w := newHolderWitness(t, ctx)
	tx := w.bound(t, ctx, w.pool)
	second, unknown := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'organization',platform_id(),$2)`, second, w.other)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 VALUES($1,$2,'owner','user','organization')`, w.other, second)
	require.NoError(t, err)

	for _, candidates := range [][]uuid.UUID{nil, {w.owner, w.admin, w.other, unknown}} {
		var n, covered, different int
		require.NoError(t, tx.QueryRow(ctx, `WITH
 batched AS MATERIALIZED (SELECT * FROM public.authz_holders(ARRAY[$1::uuid,$2::uuid,$3::uuid,$1::uuid],'{UPDATE,GRANT}','{held}',$4::uuid[])),
 singles AS MATERIALIZED (SELECT h.* FROM unnest(ARRAY[$1::uuid,$2::uuid]) n(id)
 CROSS JOIN LATERAL public.authz_holders(ARRAY[n.id],'{UPDATE,GRANT}','{held}',$4::uuid[]) h),
 diff AS ((TABLE batched EXCEPT ALL TABLE singles) UNION ALL (TABLE singles EXCEPT ALL TABLE batched))
 SELECT (SELECT count(*) FROM batched),(SELECT count(DISTINCT target) FROM batched),(SELECT count(*) FROM diff)`,
			w.target, second, unknown, candidates).Scan(&n, &covered, &different))
		require.Positive(t, n)
		require.Equal(t, 2, covered)
		require.Zero(t, different)
	}
	var empty int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM public.authz_holders('{}'::uuid[],'{UPDATE}','{held}')`).Scan(&empty))
	require.Zero(t, empty)
	for _, targets := range []any{nil, []*uuid.UUID{&w.target, nil}} {
		check, err := tx.Begin(ctx)
		require.NoError(t, err)
		_, err = check.Exec(ctx, `SELECT count(*) FROM public.authz_holders($1::uuid[],'{UPDATE}','{held}')`, targets)
		require.NoError(t, check.Rollback(ctx))
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, "22023", refused.Code)
	}
}

func TestHoldersRefuseAPathThroughAnActorsCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	tx := w.bound(t, ctx, w.pool)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err := tx.Exec(ctx, `SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],'{READ_USER_PII}','{held}')`, w.other)
	var refused *pgconn.PgError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "0A000", refused.Code)
}

// A candidate who holds through an acts-for principal is decided from the chain side: each holder of the role on the
// target is probed for the candidate's acting credential on it, and the candidate's own acting-role credentials elsewhere
// are never read. Twenty other organizations hold the platform feature role before the lending organization, so a read
// that walks the candidate's own admin credentials alongside them would grow with them (2f558b68's lockstep did).
func TestHoldersReadNothingOfACandidatesOtherActingCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	lender := uuid.Must(uuid.NewV7())
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `WITH o AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT uuidv7(),'organization',platform_id(),platform_id() FROM generate_series(1,20) RETURNING id)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT id,platform_id(),'feature-virtual-assistant','organization','platform' FROM o`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES ($1,'organization',platform_id(),$2)`, lender, w.owner)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO organization(id) VALUES ($1)`, lender)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) VALUES ($1,platform_id(),'feature-virtual-assistant','organization','platform'),($2,$1,'admin','user','organization')`, lender, w.other)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	held, base := w.holderCounts(t, ctx, conn, featureHolders)
	require.True(t, held[w.other], "the lending organization's admin holds the feature through it")
	require.True(t, held[lender])
	// the candidate's other admin credentials sort before the lender's (their resource ids are older), so a walk of the
	// candidate's own range meets every one of them before the lender
	for _, times := range []int{10, 100} {
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `WITH o AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT ('00000000-0000-7000-8000-'||lpad(to_hex($1::int*1000+g),12,'0'))::uuid,'organization',platform_id(),platform_id()
   FROM generate_series(1,$1::int) g RETURNING id)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT $2::uuid,id,'admin','user','organization' FROM o`, times, w.other)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
		again, counts := w.holderCounts(t, ctx, conn, featureHolders)
		require.Equal(t, held, again)
		require.Equal(t, base, counts, "the candidate's admin credentials elsewhere, %dx", times)
	}
}

// Each candidate that holds through a lending principal is decided from what the candidates' gathering read on the chain
// side, never by reading that side again: with N organizations holding the platform feature, each with its own admin,
// the call's reads grow by the same amount per added pair (the 2f558b68 / f0e3831b kernels read 1+2+...+N chain rows,
// one full chain range per lifted candidate).
func TestHoldersReadLinearlyInTheLiftedCandidates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	var lent []uuid.UUID
	reads := map[int]map[string][2]int64{}
	for _, n := range []int{5, 10, 20} {
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		admins := make([]uuid.UUID, n-len(lent)/2)
		for i := range admins {
			admins[i] = witnessUser(t, ctx, tx, "Lent")
		}
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		rows, err := tx.Query(ctx, `WITH a AS (SELECT admin, uuidv7() AS org FROM unnest($1::uuid[]) admin),
  e AS (INSERT INTO entity(id,entity_type,parent_id,created_by) SELECT org,'organization',platform_id(),admin FROM a),
  o AS (INSERT INTO organization(id) SELECT org FROM a),
  c AS (INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
   SELECT org,platform_id(),'feature-virtual-assistant'::public.authz_credential_role,'organization'::public.authz_entity_type,'platform'::public.authz_entity_type FROM a
   UNION ALL SELECT admin,org,'admin','user','organization' FROM a)
 SELECT org FROM a`, admins)
		require.NoError(t, err)
		for rows.Next() {
			var org uuid.UUID
			require.NoError(t, rows.Scan(&org))
			lent = append(lent, org)
		}
		rows.Close()
		require.NoError(t, rows.Err())
		lent = append(lent, admins...)
		require.NoError(t, tx.Commit(ctx))
		held, counts := w.holderCounts(t, ctx, conn, featureHolders)
		for _, a := range lent {
			require.True(t, held[a], "every lending organization and its admin hold the feature")
		}
		reads[n] = counts
	}
	for input, at20 := range reads[20] {
		for i := range at20 {
			require.Equal(t, 2*(reads[10][input][i]-reads[5][input][i]), at20[i]-reads[10][input][i],
				"%s grows by the same amount per added lending pair", input)
		}
	}
}

// Compare complete censuses of calls using the cached program. Catalog invalidation can force a rebuild even on a
// connection that already evaluated the query. Only build_edges reads authz_path_step, so its scan identifies a rebuild.
func (w holderWitness) holderCounts(t *testing.T, ctx context.Context, conn *pgxpool.Conn, query string, args ...any) (map[uuid.UUID]bool, map[string][2]int64) {
	t.Helper()
	for range 3 {
		holders, counts := w.sampleHolderCounts(t, ctx, conn, query, args...)
		if counts["authz_path_step"][0] == 0 {
			return holders, counts
		}
	}
	t.Fatal("the holders rule program rebuilt in every census sample")
	return nil, nil
}

func (w holderWitness) sampleHolderCounts(t *testing.T, ctx context.Context, conn *pgxpool.Conn, query string, args ...any) (map[uuid.UUID]bool, map[string][2]int64) {
	t.Helper()
	tx := w.bound(t, ctx, conn)
	defer func() { _ = tx.Rollback(context.Background()) }()
	counts := map[string][2]int64{}
	add := func(q string, sign int64) {
		rows, err := tx.Query(ctx, q)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var input string
			var c [2]int64
			require.NoError(t, rows.Scan(&input, &c[0], &c[1]))
			counts[input] = [2]int64{counts[input][0] + sign*c[0], counts[input][1] + sign*c[1]}
		}
		require.NoError(t, rows.Err())
	}
	const byIndex = `SELECT 'index '||i.indexrelid::regclass::text,pg_stat_get_xact_numscans(i.indexrelid),
 pg_stat_get_xact_tuples_returned(i.indexrelid) FROM pg_index i WHERE i.indrelid IN ('public.credential'::regclass,'public.entity_reference'::regclass)`
	add(byIndex, -1)
	holders := map[uuid.UUID]bool{}
	func() {
		rows, err := tx.Query(ctx, query, args...)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var a uuid.UUID
			require.NoError(t, rows.Scan(&a))
			holders[a] = true
		}
		require.NoError(t, rows.Err())
	}()
	add(byIndex, 1)
	add(`SELECT input,scans,rows_read FROM public.authz_native_stats() WHERE input NOT IN ('shared buffers hit/read','@us_compile')`, 1)
	return holders, counts
}

// A lifted criterion reached only as another criterion's requirement (here a planted one: platform support requires the
// platform feature, which organizations lend to their admins) is decided from one record of its holders, made when the
// first candidate needs it: with N support holders as candidates and N organizations holding the feature, the reads grow
// by the same amount per added pair (v5 re-read the feature's holders for every candidate: N x N). The planted requirement
// is one level (triage 91944530 Q18: a required criterion is a leaf): the seeded rows that require support go first in
// this test's database, and putting one back makes support a required criterion with its own requirement, refused 0A000.
func TestHoldersReadLinearlyInRequiredLifts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	const supportCriteria = `SELECT id FROM criterion WHERE subject_match='held' AND mode='exact' AND relation::text='support'`
	var requiring []int64
	rows, err := tx.Query(ctx, `DELETE FROM criterion_requirement WHERE required IN (`+supportCriteria+`) RETURNING criterion`)
	require.NoError(t, err)
	for rows.Next() {
		var c int64
		require.NoError(t, rows.Scan(&c))
		requiring = append(requiring, c)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, requiring, "the seed requires support from other criteria")
	_, err = tx.Exec(ctx, `INSERT INTO criterion_requirement(criterion,required)
 SELECT s.id,f.id FROM criterion s, criterion f WHERE s.id IN (`+supportCriteria+`)
  AND f.subject_match='held' AND f.mode='exact' AND f.relation::text='feature-virtual-assistant'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	var support []uuid.UUID
	reads := map[int]map[string][2]int64{}
	for _, n := range []int{5, 10, 20} {
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		added := make([]uuid.UUID, n-len(support))
		for i := range added {
			added[i] = witnessUser(t, ctx, tx, "Support")
		}
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `WITH o AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT uuidv7(),'organization',platform_id(),platform_id() FROM generate_series(1,$2::int) RETURNING id),
  s AS (INSERT INTO organization(id) SELECT id FROM o)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
  SELECT id,platform_id(),'feature-virtual-assistant'::public.authz_credential_role,'organization'::public.authz_entity_type,'platform'::public.authz_entity_type FROM o
  UNION ALL SELECT u,platform_id(),'support','user','platform' FROM unnest($1::uuid[]) u`, added, len(added))
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
		support = append(support, added...)
		held, counts := w.holderCounts(t, ctx, conn, `SELECT actor FROM public.authz_holders(ARRAY[$1::uuid],'{READ}','{held}')`, w.target)
		for _, s := range support {
			require.False(t, held[s], "support holds READ on the organization only with the feature it requires")
		}
		reads[n] = counts
	}
	for input, at20 := range reads[20] {
		for i := range at20 {
			require.Equal(t, 2*(reads[10][input][i]-reads[5][input][i]), at20[i]-reads[10][input][i],
				"%s grows by the same amount per added support holder and feature organization", input)
		}
	}
	// a chain: a criterion that required support requires it again, while support requires the feature
	chain, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = chain.Rollback(context.Background()) }()
	_, err = chain.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = chain.Exec(ctx, `INSERT INTO criterion_requirement(criterion,required) SELECT $1, id FROM criterion WHERE id IN (`+supportCriteria+`)`, requiring[0])
	require.NoError(t, err)
	require.NoError(t, chain.Commit(ctx))
	fresh, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer fresh.Release()
	nested := w.bound(t, ctx, fresh)
	defer func() { _ = nested.Rollback(context.Background()) }()
	_, err = nested.Exec(ctx, `SELECT count(*) FROM public.authz_holders(ARRAY[$1::uuid],'{READ}','{held}')`, w.target)
	var refused *pgconn.PgError
	require.ErrorAs(t, err, &refused, "a required criterion with its own requirement")
	require.Equal(t, "0A000", refused.Code)
}

// An organization holding the platform feature whose admin role does not act for it (an instance declaration of
// (organization, admin) on it with acts_for false wins for its user admins): its admins can never hold the feature
// through it, so the holders call never reads them, however many there are (v5 read every one and verified each).
func TestHoldersReadNoActingRangeThatCannotLend(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	org := uuid.Must(uuid.NewV7())
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES ($1,'organization',platform_id(),$2)`, org, w.owner)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO organization(id) VALUES ($1)`, org)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) VALUES ($1,platform_id(),'feature-virtual-assistant','organization','platform')`, org)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential_allowed_role(resource_type,resource_id,role,actor_type,acts_for,principal_roles,holder_floor,
 invitation_target_binding,direct_grant_new_holder) VALUES ('organization',$1,'admin','(exact,user)',false,'{}','immediate','none','never')`, org)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	var base map[string][2]int64
	for _, n := range []int{1, 10, 100} {
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `WITH u AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT uuidv7(),'user',platform_id(),platform_id() FROM generate_series(1,$2::int) RETURNING id)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT id,$1,'admin','user','organization' FROM u`, org, n)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
		held, counts := w.holderCounts(t, ctx, conn, featureHolders)
		require.True(t, held[org], "the organization holds its feature")
		if base == nil {
			base = counts
			continue
		}
		require.Equal(t, base, counts, "the organization's admins that cannot act for it, %dx", n)
	}
}

// The readers of a virtual contributor open to its host community are the members of the spaces its account hosts
// (member@host_community:space). On the holders path the hosted spaces are the answer's own sources: each one adds a
// constant number of reads, and nothing the members hold elsewhere is read, however much they hold.
func TestHoldersThroughTheHostCommunity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	vc, hosted := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	tx, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	members := []uuid.UUID{witnessUser(t, ctx, tx, "Hosted"), witnessUser(t, ctx, tx, "Hosted")}
	var account uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, w.owner).Scan(&account))
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES ($1,'virtual_contributor',$2,$3),($4,'space',platform_id(),$3)`,
		vc, account, w.owner, hosted)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO agent(id,entity_type,kind,status,listed,discovery_scope) VALUES ($1,'virtual_contributor','vc','ready',false,'public')`, vc)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES ($1,'virtual_contributor','who_may_read',ROW('string',NULL,NULL,'host_community')::public.authz_scalar)`, vc)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES ($1,$2,'host')`, hosted, account)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT unnest($1::uuid[]),$2,'member','user','space'`, members, hosted)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	ask := func() (map[uuid.UUID]bool, map[string][2]int64) {
		return w.holderCounts(t, ctx, conn, `SELECT actor FROM public.authz_holders(ARRAY[$1::uuid],'{READ}','{held}')`, vc)
	}
	held, base := ask()
	for _, m := range members {
		require.True(t, held[m], "a member of a hosted space reads the contributor")
	}
	require.False(t, held[w.other])
	grow := func(query string, n int, args ...any) {
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, query, append([]any{n}, args...)...)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
	}
	// the members' memberships elsewhere: nothing more is read
	for _, n := range []int{10, 100} {
		grow(`WITH s AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT uuidv7(),'space',platform_id(),platform_id() FROM generate_series(1,$1::int) RETURNING id)
 INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) SELECT m,s.id,'member','user','space' FROM s, unnest($2::uuid[]) m`, n, members)
		again, counts := ask()
		require.Equal(t, held, again)
		require.Equal(t, base, counts, "the members' memberships elsewhere, %dx", n)
	}
	// more hosted spaces without members: a constant number of reads each
	hostedReads := map[int]map[string][2]int64{}
	for _, n := range []int{10, 20, 40} {
		grow(`WITH s AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
   SELECT uuidv7(),'space',platform_id(),platform_id() FROM generate_series(1,$1::int) RETURNING id)
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) SELECT id,$2,'host' FROM s`, map[int]int{10: 10, 20: 10, 40: 20}[n], account)
		again, counts := ask()
		require.Equal(t, held, again)
		hostedReads[n] = counts
	}
	for input, at40 := range hostedReads[40] {
		for i := range at40 {
			require.Equal(t, 2*(hostedReads[20][input][i]-hostedReads[10][input][i]), at40[i]-hostedReads[20][input][i],
				"%s grows by the same amount per hosted space", input)
		}
	}
}
