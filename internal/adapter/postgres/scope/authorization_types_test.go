package scope_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

type codecQueries struct{ loads atomic.Int32 }

func (q *codecQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "selected_classes(oid,reltype)") {
		q.loads.Add(1)
	}
	return ctx
}
func (*codecQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestBoundCodecColdConnection(t *testing.T) {
	base := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	configuration := base.Config().Copy()
	configuration.MaxConns = 1
	trace := &codecQueries{}
	configuration.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer pool.Close()
	actors, err := sqlc.New(base).ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.Len(t, actors, 1)
	actor := actors[0]
	bound := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	source := scope.New(pool)
	t.Run("cold copy plan recursively loads typed nested arrays", func(t *testing.T) {
		testCopyPlanCodec(t, bound, configuration, actor)
	})
	t.Run("cold post batch recursively loads domain composite and nested arrays", func(t *testing.T) {
		postConfig := configuration.Copy()
		postTrace := &codecQueries{}
		postConfig.ConnConfig.Tracer = postTrace
		cold, err := pgxpool.NewWithConfig(ctx, postConfig)
		require.NoError(t, err)
		defer cold.Close()
		postSource := scope.New(cold)
		stamp := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
		// Same standard pgtype tuple transport as C4's issued ReadPosts adapter.
		tuple := pgtype.CompositeFields{"opaque-key", &actor, nil, nil,
			[]string{"post"}, []string(nil), []string{"tag"}, []uuid.UUID{actor}, false,
			"NEWEST", int64(20), uuid.Nil, int64(0), stamp, stamp}
		for range 2 {
			require.NoError(t, postSource.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
				var key, ordering string
				var kinds, tags []string
				var labels []uuid.UUID
				var responses []string
				err := view.QueryRow(ctx, `SELECT r.key,r.ordering,r.kinds,r.response_kinds,r.tags,r.labels
FROM unnest($1::public.post_read_batch) r`, []any{tuple}).Scan(&key, &ordering, &kinds, &responses, &tags, &labels)
				require.NoError(t, err)
				require.Equal(t, "opaque-key", key)
				require.Equal(t, "NEWEST", ordering)
				require.Equal(t, []string{"post"}, kinds)
				require.Nil(t, responses)
				require.Equal(t, []string{"tag"}, tags)
				require.Equal(t, []uuid.UUID{actor}, labels)
				return nil
			}))
		}
		require.EqualValues(t, 1, postTrace.loads.Load())
		for _, input := range []any{[]any{}, []any{nil}} {
			err := postSource.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
				var count int
				return view.QueryRow(ctx, "SELECT cardinality($1::public.post_read_batch)", input).Scan(&count)
			})
			if len(input.([]any)) == 0 {
				require.NoError(t, err)
			} else {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, "23502", pgErr.Code)
			}
		}
	})
	t.Run("cold read paths preserve ragged order and owner type arrays", func(t *testing.T) {
		coldConfig := configuration.Copy()
		pathTrace := &codecQueries{}
		coldConfig.ConnConfig.Tracer = pathTrace
		cold, err := pgxpool.NewWithConfig(ctx, coldConfig)
		require.NoError(t, err)
		defer cold.Close()
		pathSource := scope.New(cold)
		paths := []app.AuthorizationReadPath{{Path: []app.AuthorizationReadField{"canCreate"}}, {Path: []app.AuthorizationReadField{}},
			{Path: []app.AuthorizationReadField{"about", "displayName"}}, {Path: []app.AuthorizationReadField{"canCreate"}}}
		owners := []sqlc.AuthzEntityType{sqlc.AuthzEntityType("organization"), sqlc.AuthzEntityType("account")}
		for range 2 {
			require.NoError(t, pathSource.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
				var result []app.AuthorizationReadPath
				var ownerResult []sqlc.AuthzEntityType
				err := view.QueryRow(ctx, "SELECT $1::public.authz_read_path[], $2::public.authz_entity_type[]", paths, owners).Scan(&result, &ownerResult)
				require.NoError(t, err)
				require.Equal(t, paths, result)
				require.Equal(t, owners, ownerResult)
				return nil
			}))
		}
		require.EqualValues(t, 1, pathTrace.loads.Load())
		for _, test := range []struct {
			input []app.AuthorizationReadPath
			code  string
		}{
			{[]app.AuthorizationReadPath{}, ""},
			{[]app.AuthorizationReadPath{{Path: []app.AuthorizationReadField{"notADeclaredField"}}}, "22P02"},
			{[]app.AuthorizationReadPath{{Path: []app.AuthorizationReadField{"profile"}}}, "22P02"},
		} {
			err := pathSource.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
				var count int
				return view.QueryRow(ctx, "SELECT cardinality($1::public.authz_read_path[])", test.input).Scan(&count)
			})
			if test.code == "" {
				require.NoError(t, err)
			} else {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, test.code, pgErr.Code)
			}
		}
	})
	t.Run("retained connection read and savepoint keep codecs and binding", func(t *testing.T) {
		require.NoError(t, source.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			var roles []sqlc.AuthzRelation
			return view.QueryRow(ctx, "SELECT $1::public.authz_credential_role[]", []sqlc.AuthzRelation{sqlc.AuthzRelation("member")}).Scan(&roles)
		}))
		require.NoError(t, source.Write(bound, 5*time.Second, func(ctx context.Context, view *scope.View) error {
			return view.WithSavepoint(ctx, func(ctx context.Context, child *scope.View) error {
				other := app.WithActor(ctx, app.ActorContext{Requester: uuid.New(), Effective: uuid.New()})
				_, err := child.Exec(other, "SELECT 1")
				require.ErrorIs(t, err, app.ErrActorUnbound)
				return nil
			})
		}))
		require.EqualValues(t, 1, trace.loads.Load())
	})
	t.Run("reserved session first raw statement", func(t *testing.T) {
		require.NoError(t, source.WithSession(bound, time.Second, func(ctx context.Context, session *scope.Session) error {
			return session.Write(ctx, 5*time.Second, func(ctx context.Context, view *scope.View) error {
				var roles []sqlc.AuthzRelation
				return view.QueryRow(ctx, "SELECT $1::public.authz_credential_role[]", []sqlc.AuthzRelation{sqlc.AuthzRelation("member")}).Scan(&roles)
			})
		}))
		require.EqualValues(t, 2, trace.loads.Load())
	})
	t.Run("invite composite includes nullable email target and raw roles", func(t *testing.T) {
		type candidate struct {
			Resource uuid.UUID
			Kind     string
			Target   *uuid.UUID
			Roles    []sqlc.AuthzRelation
		}
		input := []candidate{{actor, "email", nil, []sqlc.AuthzRelation{sqlc.AuthzRelation("member")}}, {actor, "actor", &actor, []sqlc.AuthzRelation{}}}
		require.NoError(t, source.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			var output []candidate
			err := view.QueryRow(ctx, "SELECT $1::public.authz_membership_invite_candidate[]", input).Scan(&output)
			require.NoError(t, err)
			require.Equal(t, input, output)
			return nil
		}))
	})
	t.Run("normal authz port encodes demands and reaches actual entry refusal", func(t *testing.T) {
		unknown := uuid.New()
		unregistered := app.WithActor(ctx, app.ActorContext{Requester: unknown, Effective: unknown})
		err := source.Read(unregistered, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			_, err := view.EvaluateAuthorization(ctx, []app.AuthorizationDemand{{Target: actor, Privilege: "READ"}}, false)
			return err
		})
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "AKZ01", pgErr.Code)
	})
	t.Run("role change arrays retain absent removal privilege", func(t *testing.T) {
		type change struct {
			Role      sqlc.AuthzRelation
			Change    string
			Privilege *string
			Allowed   bool
		}
		type placement struct {
			Role    sqlc.AuthzRelation
			Allowed bool
		}
		require.NoError(t, source.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			var changes []change
			var additions []placement
			err := view.QueryRow(ctx, `SELECT ARRAY[ROW('member','remove',NULL,false)::public.authz_membership_role_change],
ARRAY[ROW('admin',false)::public.authz_membership_role_placement]`).Scan(&changes, &additions)
			require.NoError(t, err)
			require.Equal(t, []change{{sqlc.AuthzRelation("member"), "remove", nil, false}}, changes)
			require.Equal(t, []placement{{sqlc.AuthzRelation("admin"), false}}, additions)
			return nil
		}))
	})
}

// The pool's AfterConnect loads the authorization types once per physical connection, before any request: a warm
// connection serves requests without a type load, and a database that does not declare the types fails the connection.
func TestAuthorizationTypesLoadOnConnect(t *testing.T) {
	base := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	configuration := base.Config().Copy()
	configuration.MinConns, configuration.MaxConns = 1, 1
	trace := &codecQueries{}
	configuration.ConnConfig.Tracer = trace
	configuration.AfterConnect = scope.PrepareConnection
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer pool.Close()
	require.Eventually(t, func() bool { return pool.Stat().IdleConns() == 1 }, 10*time.Second, 20*time.Millisecond) // constructed, AfterConnect done
	require.EqualValues(t, 1, trace.loads.Load(), "the warm connection loaded the types before any request")
	actors, err := sqlc.New(base).ServiceActor(ctx, "core")
	require.NoError(t, err)
	bound := app.WithActor(ctx, app.ActorContext{Requester: actors[0], Effective: actors[0]})
	for range 2 {
		require.NoError(t, scope.New(pool).Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			var count int
			return view.QueryRow(ctx, "SELECT cardinality($1::public.post_read_batch)", []any{}).Scan(&count)
		}))
	}
	require.EqualValues(t, 1, trace.loads.Load(), "no request loads a type")
	empty := testkit.EmptyDatabase(t).Config().Copy()
	empty.AfterConnect = scope.PrepareConnection
	undeclared, err := pgxpool.NewWithConfig(ctx, empty)
	require.NoError(t, err)
	defer undeclared.Close()
	require.ErrorContains(t, undeclared.Ping(ctx), "load bound authorization types")
}

type pageQueries struct{ runs atomic.Int32 }

func (q *pageQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: ReadSubtreePage ") {
		q.runs.Add(1)
	}
	return ctx
}
func (*pageQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// wire counts what a connection writes to and reads from the server.
type wire struct {
	net.Conn
	read, written, writes *atomic.Int64
}

func (w wire) Read(b []byte) (int, error) {
	n, err := w.Conn.Read(b)
	w.read.Add(int64(n))
	return n, err
}

func (w wire) Write(b []byte) (int, error) {
	n, err := w.Conn.Write(b)
	w.written.Add(int64(n))
	w.writes.Add(1)
	return n, err
}

// The pool's AfterConnect plans the hot statements without executing them: before any
// request each is registered by SQL text and holds its generic plan. The planning identity ends before the
// connection enters the pool. A request's page statement then reuses the prepared statement and its plan.
// Planning shares one round trip and returns no plan text (#57).
func TestPrepareConnectionPlansHotStatementsWithoutExecuting(t *testing.T) {
	base := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	configuration := base.Config().Copy()
	configuration.MinConns, configuration.MaxConns = 1, 1
	pages := &pageQueries{}
	configuration.ConnConfig.Tracer = pages
	configuration.AfterConnect = scope.PrepareConnection
	var read, written, writes atomic.Int64
	configuration.ConnConfig.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
		return wire{conn, &read, &written, &writes}, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer pool.Close()
	require.Eventually(t, func() bool { return pool.Stat().IdleConns() == 1 }, 10*time.Second, 20*time.Millisecond)
	hot := []string{"ReadRouteResolution", "ReadKeyedFaces", "ReadCardFaces", "ReadPostFace", "ReadDocumentFaces", "ReadForumPage", "ReadSpaceNavigation",
		"ReadSpaceEventWindow", "ReadManualPostFeed", "ReadPlainPostFace", "ReadViewerFace", "ReadSubtreePage",
		"ReadLastVisibleActivity", "ReadActorAccounts", "ReadActorSettingFacts", "ReadActorAdmission", "NotificationInbox",
		"MembershipRequestRows", "MembershipTransitions", "MembershipJoiningSpaces", "ViewerOpenRequests", "GraphSpacePlans",
		"GraphSpaceBodies", "ReadSpaceStages", "ReadUploadAuthorization", "MembershipInviteDirectory"}
	require.Less(t, read.Load(), written.Load(), "connecting read back no plan text, only less than the statement text it sent")
	require.Less(t, writes.Load(), int64(2*len(hot)), "one round trip to prepare each statement, one shared to plan them all")
	var unbound bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NULL
 AND nullif(current_setting('app.requester',true),'') IS NULL`).Scan(&unbound))
	require.True(t, unbound, "the planning identity ends before the connection is borrowed")
	plans := func() map[string][2]int64 {
		rows, err := pool.Query(ctx, `SELECT split_part(statement,' ',3),generic_plans,custom_plans FROM pg_prepared_statements
 WHERE statement LIKE '-- name: %'`)
		require.NoError(t, err)
		out := map[string][2]int64{}
		for rows.Next() {
			var name string
			var generic, custom int64
			require.NoError(t, rows.Scan(&name, &generic, &custom))
			out[name] = [2]int64{generic, custom}
		}
		require.NoError(t, rows.Err())
		return out
	}
	before := plans()
	for _, name := range hot {
		require.Contains(t, before, name, "prepared on connect")
		require.Positive(t, before[name][0], "%s holds its generic plan", name)
		require.Zero(t, before[name][1], "%s planned no custom plan", name)
	}
	require.Zero(t, pages.runs.Load(), "connecting executed no page statement")
	actors, err := sqlc.New(base).ServiceActor(ctx, "core")
	require.NoError(t, err)
	bound := app.WithActor(ctx, app.ActorContext{Requester: actors[0], Effective: actors[0]})
	source := scope.New(pool)
	require.NoError(t, source.QueryOperation(bound, 5*time.Second, func(ctx context.Context) error {
		return source.Read(ctx, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
			_, err := sqlc.New(view).ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams{First: 1, Fields: []string{}, Can: []string{}, FilterKeys: []string{}})
			return err
		})
	}))
	require.Equal(t, [2]int64{before["ReadKeyedFaces"][0] + 1, 0}, plans()["ReadKeyedFaces"], "the first batch reused the prepared plan")
	require.NoError(t, source.Read(bound, 5*time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
		_, err := sqlc.New(view).ReadSubtreePage(ctx, sqlc.ReadSubtreePageParams{First: 1, Fields: []string{}, Can: []string{}, FilterKeys: []string{}})
		return err
	}))
	after := plans()
	require.Equal(t, int32(1), pages.runs.Load(), "the request ran the page statement")
	require.Equal(t, [2]int64{before["ReadSubtreePage"][0] + 1, 0}, after["ReadSubtreePage"], "on the prepared statement and its generic plan")
}
