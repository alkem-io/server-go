package postgres_test

import (
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCollaborationDocumentStorage(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	actor := publicationUsers(t, pool, 1)[0]
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	var space, doc uuid.UUID
	err = pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'collab-fixture','Collaboration','{
 "allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, actor).Scan(&space)
	require.NoError(t, err)
	err = pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Memo',NULL,NULL,$2,'richtext'),'richtext','standalone')
 RETURNING id`, space, actor).Scan(&doc)
	require.NoError(t, err)

	row, err := store.CollaborationDocument(ctx, doc)
	require.NoError(t, err)
	require.Equal(t, "richtext", row.Type)
	require.Equal(t, "auto", row.PreviewMode)
	require.Nil(t, row.Content)
	require.Nil(t, row.Preview)

	content, preview, asset := uuid.New(), uuid.New(), uuid.New()
	for _, file := range []uuid.UUID{content, preview, asset} {
		hash := sha256.Sum256(file[:])
		_, err := pool.Exec(ctx, `WITH stored AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,36,true) RETURNING content_hash
) INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 SELECT $3,$4,content_hash,'image/png',36,'fixture.png','{"format":"image/png","format_version":1}',$5 FROM stored`,
			hash[:], postgres.BlobNameForTest(file.String()), file, row.Bucket, actor)
		require.NoError(t, err)
	}
	require.NoError(t, store.AttachCollaborationContent(ctx, doc, content))
	require.NoError(t, store.SaveCollaborationDocument(ctx, doc, 1, nil))
	require.NoError(t, store.AttachCollaborationPreview(ctx, doc, preview, content, 1, sha256.Sum256(content[:]), row.PreviewSettings))
	row, err = store.CollaborationDocument(ctx, doc)
	require.NoError(t, err)
	require.Equal(t, int64(1), row.Version)
	require.Equal(t, content, *row.Content)
	require.Equal(t, preview, *row.Preview)
	require.NoError(t, store.SaveCollaborationDocument(ctx, doc, 2, nil))
	row, err = store.CollaborationDocument(ctx, doc)
	require.NoError(t, err)
	require.Equal(t, int64(2), row.Version)
	require.Equal(t, content, *row.Content)

	_, err = pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, doc, asset)
	require.NoError(t, err)
	files, err := store.CollaborationFileIDs(ctx, doc)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{content, preview, asset}, files)
	require.NoError(t, store.RetireCollaborationFiles(ctx, doc, []uuid.UUID{asset}))
	files, err = store.CollaborationFileIDs(ctx, doc)
	require.NoError(t, err)
	require.Contains(t, files, asset)
	require.NoError(t, store.RetireCollaborationFiles(ctx, doc, nil))
	files, err = store.CollaborationFileIDs(ctx, doc)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{content, preview}, files)
	require.NoError(t, store.RecordCollaborationContribution(ctx, doc, []uuid.UUID{actor}))
	var emitted bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM outbox WHERE aggregate_id=$1 AND kind='document.edited.v1')`, doc).Scan(&emitted))
	require.True(t, emitted)
}
