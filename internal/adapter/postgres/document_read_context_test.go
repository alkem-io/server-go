package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestDocumentCreatorOmitsMissingID(t *testing.T) {
	t.Parallel()
	require.Nil(t, documentCreator(uuid.Nil))
	id := uuid.New()
	require.Equal(t, &id, documentCreator(id))
}

func TestDocumentReadsRequireTheRequesterAndReuseTheBoundStore(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	base := context.Background()
	owner := createTestUser(t, base, pool, "document-read-"+uuid.NewString(), uuid.NewString()+"@example.test").UserID
	document := uuid.New()

	config := pool.Config().Copy()
	config.ConnConfig.Tracer = SQLTracer{}
	traced, err := pgxpool.NewWithConfig(base, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	reads := []struct {
		name string
		read func(context.Context, *Store) error
	}{
		{"session", func(ctx context.Context, bound *Store) error {
			_, err := bound.DocumentSessionState(ctx, document)
			return err
		}},
		{"face", func(ctx context.Context, bound *Store) error {
			faces, err := bound.DocumentFaces(ctx, []app.PostFaceRow{{ID: document, Allowed: []string{"docType"}}}, app.DocumentFaceRead{})
			require.Empty(t, faces, "absent documents cannot produce an authorized face")
			return err
		}},
		{"upload", func(ctx context.Context, bound *Store) error {
			_, err := bound.UploadAuthorization(ctx, document, "FILE_UPLOAD", false)
			return err
		}},
		{"occurrence", func(ctx context.Context, bound *Store) error {
			verdict, err := bound.FileOccurrenceAccess(ctx, owner, uuid.New(), app.FileAccessRequest{})
			require.Equal(t, app.FileOccurrenceVerdict{}, verdict, "an absent FILE has no readable occurrence")
			return err
		}},
	}
	missing := app.WithActor(base, app.ActorContext{Effective: owner})
	ctx := app.WithActor(base, app.ActorContext{Requester: owner, Effective: owner})
	for _, read := range reads {
		t.Run(read.name, func(t *testing.T) {
			require.ErrorIs(t, read.read(missing, store), app.ErrActorUnbound, "no repository may fall through to a pool read without requester")
		})
	}
	independent := []struct {
		name string
		read func(context.Context, *Store) error
	}{reads[1], reads[3]}
	for _, read := range independent {
		require.NoError(t, read.read(ctx, store), "empty/no-FILE reads open their bounded context")
	}

	require.NoError(t, store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		var transaction int64
		require.NoError(t, bound.db.QueryRow(ctx, `SELECT txid_current()`).Scan(&transaction))
		for _, read := range independent {
			require.NoError(t, read.read(ctx, bound.Store), read.name)
			var requester, effective uuid.UUID
			var current int64
			require.NoError(t, bound.db.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid,txid_current()`).Scan(&requester, &effective, &current))
			require.Equal(t, owner, requester)
			require.Equal(t, owner, effective)
			require.Equal(t, transaction, current, "every repository remains in the caller's transaction")
		}
		return nil
	}))
	stats := &app.SQLStats{}
	ctx = app.WithSQLStats(ctx, stats)
	require.NoError(t, store.WithReadScope(ctx, func(scoped context.Context) error {
		for _, read := range independent {
			require.NoError(t, read.read(scoped, store), read.name)
		}
		return nil
	}))
	queries, _ := stats.Snapshot()
	require.Equal(t, 3, queries, "one pair SET and two independently executable empty/no-FILE repository reads")
	require.Equal(t, 2, stats.Controls(), "one BEGIN and COMMIT across the global repository calls")
}
