package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const searchSpaceFacts = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "allow_platform_support_as_admin":false,"parent_rights_policy":"inherit","visibility":"active"}`

// searchFixture is one space graph holding each indexed entity type: a space with a callout, a response, the
// callout's content document, a standalone document, a user and an organization.
type searchFixture struct {
	pool                                     *pgxpool.Pool
	store                                    *Store
	ctx                                      context.Context //nolint:containedctx // the fixture's bound service-actor context
	user, org, space, callout, response, doc uuid.UUID
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	f := &searchFixture{pool: pool}
	handle := "search-" + uuid.NewString()[:8]
	var account uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM create_user_graph($1,$2,'Searcher','Witness','Searcher')
 g`, handle, handle+"@example.test").Scan(&f.user, &account))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Search organization',p_created_by=>$1)->>'organization_id')::uuid`, f.user).Scan(&f.org))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Search space',$2::jsonb,$3,$4)`,
		handle, searchSpaceFacts, account, f.user).Scan(&f.space))
	post := func(parent uuid.UUID, name string, responses *string) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types)
 VALUES(create_entity_with_profile('post',$1,NULL,$2,NULL,NULL,$3),'text',CASE $4::text WHEN 'text' THEN ARRAY['post'] ELSE '{}'::text[] END) RETURNING id`,
			parent, name, f.user, responses).Scan(&id))
		return id
	}
	text := "text"
	f.callout = post(f.space, "Search callout", &text)
	f.response = post(f.callout, "Search response", nil)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Search whiteboard',NULL,NULL,$2,'excalidraw'),'excalidraw','content') RETURNING id`,
		f.callout, f.user).Scan(&f.doc))
	f.store = NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
	f.ctx = provisioningFixtureContext(t, f.store)
	return f
}
