package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Space.subspaces reads, under the package's plan audit, the first children its largest first asks for: 25 of 80
// (alkem-io/server-go#237).
func TestSpaceChildrenReadTheirFirstUnderThePlanAudit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var admin, account, root uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Limits','Admin','Limits admin') g) x`, uuid.NewString()+"@example.test").Scan(&admin, &account))
	const facts = `{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}`
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'limits-'||gen_random_uuid(),'Limits root',$1::jsonb,$2,$3)`,
		facts, account, admin).Scan(&root))
	_, err = tx.Exec(ctx, `SELECT create_space_graph($1,'limits-'||gen_random_uuid(),'Child '||n,$2::jsonb,NULL,$3) FROM generate_series(1,80) n`,
		root, facts, admin)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	bounded, cancel := context.WithTimeout(app.WithActor(ctx, app.ActorContext{Requester: admin, Effective: admin}), 30*time.Second)
	defer cancel()
	for _, first := range []int{25, 0} {
		withFirst := app.WithBootFields(bounded, app.BootFields{SubspacePaths: [][]app.BootSpaceStep{{{First: first}}, {{Parent: true}, {First: 3}}}})
		page, err := store.ReadSubtreePage(withFirst, app.SubtreeQuery{Root: root, IncludeRoot: true, RequireRoot: true,
			Selection: app.SpaceSelection{Fields: []string{"id", "subspaces"}}}, nil, nil, 1)
		require.NoError(t, err)
		require.Len(t, page.Headers[root].ChildIDs, max(first, 3), "the largest first of the operation's subspaces lists, of 80 children")
	}
}
