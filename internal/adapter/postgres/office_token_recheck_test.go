package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The re-check of a stored Office token reads the file's content document and then decides one privilege on it. Neither read
// is a transaction of its own (no BEGIN or COMMIT around it). The lookup asks nothing of an actor, so it is one statement
// with no actor binding; the verdict is sent with the binding.
func TestOfficeTokenRecheckReadsRunWithoutATransactionFrame(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	config := pool.Config().Copy()
	config.ConnConfig.Tracer = postgres.QueryTracer(false)
	traced, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	owner := publicationUsers(t, pool, 1)[0]
	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('recheck','fs','/recheck')`)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	file, err := store.PublishFile(ctx, publicationOf(owner, owner, []byte("recheck "+uuid.NewString()), "doc.pdf"),
		func(context.Context, string, string) error { return nil })
	require.NoError(t, err)
	document := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id) VALUES('`+document.String()+`','office_text','`+file.ID.String()+`');
 INSERT INTO profile(entity_id,entity_type,display_name) VALUES('`+document.String()+`','document','Recheck')`)
		return err
	}))

	cost := func(read func(context.Context)) (queries, controls int) {
		stats := &app.SQLStats{}
		read(app.WithSQLStats(ctx, stats))
		queries, _ = stats.Snapshot()
		return queries, stats.Controls()
	}
	var found uuid.UUID
	queries, controls := cost(func(ctx context.Context) {
		var err error
		found, err = store.ContentDocumentOf(ctx, file.ID)
		require.NoError(t, err)
	})
	require.Equal(t, document, found)
	require.Equal(t, 1, queries, "the lookup alone, with no actor binding")
	require.Zero(t, controls, "no BEGIN or COMMIT")

	guard := &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}
	request := app.EntityAuthzCheckRequest{Entity: document, Privilege: "READ", Actor: owner}
	var framed, single bool
	framedQueries, framedControls := cost(func(ctx context.Context) {
		var err error
		framed, err = (&app.EntityAuthzCheckService{Guard: guard}).Check(ctx, request)
		require.NoError(t, err)
	})
	require.Equal(t, 2, framedControls, "an ordinary read transaction is framed by BEGIN and COMMIT")
	require.Equal(t, 2, framedQueries, "the actor bind and the verdict")
	queries, controls = cost(func(ctx context.Context) {
		var err error
		single, err = (&app.EntityAuthzCheckService{Guard: guard, Read: store.WithQueryRead}).Check(ctx, request)
		require.NoError(t, err)
	})
	require.Equal(t, framed, single, "the same verdict")
	require.Equal(t, 2, queries, "the actor binding and the verdict")
	require.Zero(t, controls, "no BEGIN or COMMIT")
}
