package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The authorized subtree's admission and budget, asked of the C entry for its bound acting identity on real rows (they
// were a guard block over the deleted PL/pgSQL walker that stubbed its evaluator): a zero budget decides only the root and
// the cursor; types reached only through stop types spend no visit; the cursor obeys the scoped kind filter; a welcome walk
// spends no visit on an intermediary of an unrequested type. Row 0 follows ROW0-CONTRACT 67025eb3.
func TestSubtreeAdmissionAndBudgetOnTheGraphCore(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var owner, account uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (v->>'user_id')::uuid,(v->>'account_id')::uuid
 FROM (SELECT create_user_graph(NULL,$1,'F2','Guard','F2 guard') v) g`, uuid.NewString()+"@example.test").Scan(&owner, &account))
	const facts = `{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,` +
		`"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}`
	space := func(parent uuid.UUID, name string, acct *uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,$4::jsonb,$5,$6)`,
			parent, "f2-"+uuid.NewString()[:8], name, facts, acct, owner).Scan(&id))
		return id
	}
	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	root := space(platform, "F2 root", &account)
	parent := space(root, "F2 parent", nil)
	admitted := space(parent, "F2 cursor", nil)
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, owner.String())
	require.NoError(t, err)

	type status struct {
		privileges        []string
		valid, ended      bool
		visited, rows     int
		resumeAfterIsNull bool
	}
	ask := func(t *testing.T, sql string, args ...any) status {
		t.Helper()
		rows, err := tx.Query(ctx, `SELECT rank,privileges::text[],cursor_valid,visited,resume_after IS NULL,ended FROM public.authz_subtree_batch(`+sql+`)
 b(rank,id,depth,parent_id,privileges,cursor_valid,visited,resume_after,ended)`, args...)
		require.NoError(t, err)
		defer rows.Close()
		var s status
		for rows.Next() {
			var rank int64
			var privileges []string
			var valid, null, ended bool
			var visited int
			require.NoError(t, rows.Scan(&rank, &privileges, &valid, &visited, &null, &ended))
			s.rows++
			if rank == 0 {
				s = status{privileges: privileges, valid: valid, visited: visited, resumeAfterIsNull: null, ended: ended, rows: s.rows}
			}
		}
		require.NoError(t, rows.Err())
		return s
	}
	const asked = `'{READ,READ_META}'::public.authz_privilege[]`
	held := ask(t, `$1,true,2,true,NULL,`+asked+`,NULL,false,0`, root).privileges
	require.NotEmpty(t, held, "the owner reads its root")

	t.Run("a zero budget decides only the root and the cursor", func(t *testing.T) {
		for _, c := range []struct {
			name     string
			root     uuid.UUID
			after    *uuid.UUID
			readable bool
			valid    bool
		}{
			{"visible root", root, nil, true, true},
			{"unknown root", uuid.New(), nil, false, false},
			{"admitted deep cursor", root, &admitted, true, true},
			{"out-of-branch cursor", root, ptr(uuid.New()), true, false},
		} {
			s := ask(t, `$1,true,2,true,NULL,`+asked+`,$2,false,0`, c.root, c.after)
			require.Equal(t, 1, s.rows, c.name)
			require.Equal(t, c.valid, s.valid, c.name)
			require.Zero(t, s.visited, c.name)
			require.True(t, s.resumeAfterIsNull, c.name)
			require.Equal(t, !c.valid, s.ended, c.name)
			if c.readable {
				require.Equal(t, held, s.privileges, c.name)
			} else {
				require.Empty(t, s.privileges, c.name)
			}
		}
	})
	t.Run("types reached only through stop types spend no visit", func(t *testing.T) {
		s := ask(t, `$1,true,2,false,'{post}',`+asked+`,NULL,false,1,'{space}'`, root)
		require.Equal(t, status{privileges: held, valid: true, visited: 0, resumeAfterIsNull: true, ended: true, rows: 1}, s)
	})
	t.Run("the cursor obeys the scoped kind filter", func(t *testing.T) {
		s := ask(t, `$1,true,2,false,'{space}',`+asked+`,$2,false,0,'{}','{}','{space}'`, root, admitted)
		require.False(t, s.valid)
		require.Zero(t, s.visited)
	})
	t.Run("a welcome walk spends no visit on an unrequested intermediary", func(t *testing.T) {
		s := ask(t, `$1,true,2,false,'{post}',`+asked+`,NULL,false,1,'{}',NULL,NULL,true`, root)
		require.Equal(t, status{privileges: held, valid: true, visited: 0, resumeAfterIsNull: true, ended: true, rows: 1}, s)
	})
}

func ptr(u uuid.UUID) *uuid.UUID { return &u }
