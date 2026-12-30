package graphql_test

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// racingDirect is the store with a statement run before each round of a DIRECT scan, as another request's commit would
// land between two rounds.
type racingDirect struct {
	*postgres.Store
	before func(round int)
}

func (r racingDirect) DirectScan(input app.MembershipListInput) func(context.Context, int) (app.RoundRead[app.DirectCandidate], map[app.AuthorizationPrivilege]bool, error) {
	scan := r.Store.DirectScan(input)
	round := 0
	return func(ctx context.Context, span int) (app.RoundRead[app.DirectCandidate], map[app.AuthorizationPrivilege]bool, error) {
		round++
		r.before(round)
		return scan(ctx, span)
	}
}

// The grant verdicts the first round of candidates(entry: DIRECT) reads serve its later rounds, so the rounds run in one
// snapshot even where no request-wide read scope wraps the query (this mount has none, as a WebSocket query has none):
// a grant revoked and a candidate added between two rounds change nothing for the request that began before them, and
// the next request sees both (alkem-io/server-go#237).
func TestDirectCandidatesRoundsShareOneSnapshotOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	ctx := t.Context()
	racer := f.user(t, "racer")
	f.grant(t, racer, f.space, "member")
	f.grant(t, racer, f.subspace, "member", "admin")
	candidate := func(n int) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'race-'||$1::int||'-'||gen_random_uuid()||'@example.test','Race','Candidate',
		 'Race candidate '||lpad($1::text,2,'0'))->>'user_id')::uuid`, n).Scan(&id))
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$3)`, id, f.space, f.admin)
		require.NoError(t, err)
		return id
	}
	early := []uuid.UUID{candidate(1), candidate(2), candidate(3), candidate(4)}
	// the first three hold the role on the subspace already: the first round refuses them all and a second round is needed
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) SELECT u,'member',$1,$2 FROM unnest($3::uuid[]) u`,
		f.subspace, f.admin, early[:3])
	require.NoError(t, err)

	store := registeredStore(t, pgscope.New(f.pool))
	var late uuid.UUID
	var mu sync.Mutex
	var rounds int
	var raced error
	racing := racingDirect{Store: store, before: func(round int) {
		mu.Lock()
		defer mu.Unlock()
		rounds = round
		if round != 2 {
			return
		}
		// another request's commit, after the first round read: the caller's only grant is revoked and a candidate that sorts
		// among the page's rows is added to the parent's roster
		_, raced = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, racer, f.subspace)
		if raced == nil {
			err := f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'race-late-'||gen_random_uuid()||'@example.test','Race','Candidate',
			 'Race candidate 09')->>'user_id')::uuid`).Scan(&late)
			if err == nil {
				_, raced = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$3)`, late, f.space, f.admin)
			} else {
				raced = err
			}
		}
	}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(), Resolvers: &resolver.Resolver{Svc: &app.Services{
		Boot:            &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store},
		Viewer:          &app.ViewerService{Reader: store},
		MembershipRoles: &app.MembershipRoleService{Tx: store, Candidates: racing, Reader: store},
		Membership:      &app.MembershipService{Repository: store, Reader: store},
	}}}), true, false)

	page := f.candidates(t, racer, f.subspace, "member", 2, nil, nil)
	mu.Lock()
	require.NoError(t, raced)
	require.GreaterOrEqual(t, rounds, 2, "the three refused candidates cost a second round, which the commit preceded")
	mu.Unlock()
	require.Empty(t, page.Errors, "the request began while the caller held the grant")
	require.NotEmpty(t, page.Data.Candidates.Edges)
	require.Equal(t, early[3], page.Data.Candidates.Edges[0].Node.ID)
	for _, edge := range page.Data.Candidates.Edges {
		require.NotEqual(t, late, edge.Node.ID, "a candidate added after the first round is not served under the grant read before it")
	}

	// the next request sees the commit: the grant is gone
	again := f.candidates(t, racer, f.subspace, "member", 2, nil, nil)
	require.Len(t, again.Errors, 1)
	require.Equal(t, "FORBIDDEN", again.Errors[0].Extensions.Code)
}
