package postgres

import (
	"context"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The directory reads the agents of a decided span once as a set, never once per candidate, and not at all for a span of
// users or organizations, which have no agent. An organization search reads the contact details of the organizations its
// terms did not meet by name once, by their ids. Running the statement here also puts it under the package-wide plan guard
// with its forced generic plan.
func TestDirectoryActorsReadAgentsOncePerSpanAndNotForUsers(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, account := modelUser(t, pool)
	for range 11 {
		modelUser(t, pool)
	}
	for range 7 {
		_, err := pool.Exec(t.Context(), `SELECT create_agent_graph($1,NULL,'Directory VC '||gen_random_uuid(),'generic','{}','none',p_created_by=>$2)`, account, viewer)
		require.NoError(t, err)
	}
	for range 3 { // organizations the terms meet only in their contact email
		_, err := pool.Exec(t.Context(), `SELECT create_organization('dir-'||left(gen_random_uuid()::text,8),'Directory organization',
 p_contact_email=>'office@dirplan.test',p_created_by=>$1,p_creator_roles=>false)`, viewer)
		require.NoError(t, err)
	}
	// the statement names the kinds that have an agent: they are the kinds the agent table allows, so a kind added to its
	// check must be added to the statement too
	var constraint string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
 WHERE c.conrelid='agent'::regclass AND c.contype='c' AND pg_get_constraintdef(c.oid) LIKE '%virtual_contributor%'`).Scan(&constraint))
	kinds := regexp.MustCompile(`'([a-z_]+)'::`).FindAllStringSubmatch(constraint, -1)
	require.NotEmpty(t, kinds, constraint)
	for _, kind := range kinds {
		require.Contains(t, sqlc.DirectoryActors, "'"+kind[1]+"'", "the directory reads the agents of every kind the agent table allows")
	}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: viewer, Effective: viewer})
	require.NoError(t, store.WithReadTransactionOptions(ctx, pgx.TxOptions{}, func(ctx context.Context, b *BoundStore) error {
		agentReads := func() (n int64) {
			require.NoError(t, b.db.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan+COALESCE(idx_scan,0)),0)::bigint
 FROM pg_stat_xact_user_tables WHERE relname='agent'`).Scan(&n))
			return n
		}
		before := agentReads()
		allowed, page, _, err := b.DirectoryActors(ctx, app.DirectoryQuery{Types: []string{"user"}, First: 5})
		require.NoError(t, err)
		require.True(t, allowed)
		require.Len(t, page, 5)
		require.Zero(t, agentReads()-before, "a page of users never touches the agent table")

		before = agentReads()
		allowed, page, _, err = b.DirectoryActors(ctx, app.DirectoryQuery{Types: []string{"virtual_contributor"}, First: 5})
		require.NoError(t, err)
		require.True(t, allowed)
		require.Len(t, page, 5)
		require.EqualValues(t, 1, agentReads()-before, "five virtual contributors, one read of their agents")

		organizationReads := func() (n int64) {
			require.NoError(t, b.db.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan+COALESCE(idx_scan,0)),0)::bigint
 FROM pg_stat_xact_user_tables WHERE relname='organization'`).Scan(&n))
			return n
		}
		before = organizationReads()
		terms := "DIRPLAN"
		allowed, page, _, err = b.DirectoryActors(ctx, app.DirectoryQuery{Types: []string{"organization"}, Terms: &terms, First: 5})
		require.NoError(t, err)
		require.True(t, allowed)
		require.Len(t, page, 3, "met in the contact email, under the registered viewer's READ_ORGANIZATION_DETAILS")
		require.EqualValues(t, 1, organizationReads()-before, "the unnamed organizations' details, one read by their ids")
		return nil
	}))
}
