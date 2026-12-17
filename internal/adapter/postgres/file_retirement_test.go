package postgres_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestClosingDocumentRetiresOnlyItsUnkeptAndUnsharedFiles(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	actor := publicationUsers(t, pool, 1)[0]
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	var space, item, other uuid.UUID
	kept, retired, shared, content, preview := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	owned := []uuid.UUID{kept, retired, shared, content, preview}
	const size = int64(36)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Files','{"allow_subspaces":false,
 "allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed",
 "allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "close-"+uuid.NewString(), actor).Scan(&space))
		for _, owner := range []*uuid.UUID{&item, &other} {
			require.NoError(t, tx.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Whiteboard',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone')
 RETURNING id`, space, actor).Scan(owner))
		}
		_, err := tx.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=1024 WHERE entity_id=$1`, item)
		require.NoError(t, err)
		for _, file := range owned {
			hash := sha256.Sum256([]byte(file.String()))
			_, err = tx.Exec(ctx, `WITH stored AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash
) INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $4,$5,content_hash,'image/png',$3,'image.png','{"format":"image/png","format_version":1}',$6,'attached' FROM stored`,
				hash[:], postgres.BlobNameForTest(file.String()), size, file, item, actor)
			require.NoError(t, err)
		}
		_, err = tx.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=ANY($2)`, item, owned)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE document SET content_file_id=$2,preview_file_id=$3 WHERE id=$1`, item, content, preview)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 SELECT id::text,id,$1,'write',now()+interval '1 hour' FROM unnest($2::uuid[]) AS ids(id)`, actor, []uuid.UUID{retired, shared})
		require.NoError(t, err)
		// A legacy cross-bucket owner: the other document owns a file in the item's bucket, so the item's close leaves it.
		_, err = tx.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, other, shared)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE document SET preview_file_id=$2 WHERE id=$1`, other, shared)
		return err
	}))

	rollBack := errors.New("abort the close after retiring files")
	closeDocument := func(keep []uuid.UUID, result error) error {
		return source.Write(ctx, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
			if err := store.BindView(view).RetireUnreferencedItemFiles(ctx, item, keep); err != nil {
				return err
			}

			return result
		})
	}
	var files, refs, tokens []uuid.UUID
	var used int64
	state := func() {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM file WHERE bucket_id=$1),
 ARRAY(SELECT id FROM file WHERE owner_entity_id=$1), ARRAY(SELECT file_id FROM access_tokens),
 (SELECT sum(size)::bigint FROM file WHERE bucket_id=$1)`, item).Scan(&files, &refs, &tokens, &used))
	}
	require.ErrorIs(t, closeDocument([]uuid.UUID{kept}, rollBack), rollBack)
	state()
	require.ElementsMatch(t, owned, files)
	require.ElementsMatch(t, []uuid.UUID{kept, retired, content, preview}, refs)
	require.ElementsMatch(t, []uuid.UUID{retired, shared}, tokens)
	require.Equal(t, 5*size, used)

	require.NoError(t, closeDocument([]uuid.UUID{kept}, nil))
	require.NoError(t, closeDocument([]uuid.UUID{kept}, nil), "repeating a committed close is harmless")
	state()
	require.ElementsMatch(t, []uuid.UUID{kept, shared, content, preview}, files)
	require.ElementsMatch(t, []uuid.UUID{kept, content, preview}, refs)
	require.Equal(t, []uuid.UUID{shared}, tokens)
	require.Equal(t, 4*size, used)

	retiredHash := sha256.Sum256([]byte(retired.String()))
	var retained int
	var pointers, otherRef bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM blob WHERE content_hash=$5 AND committed),
 EXISTS(SELECT FROM document WHERE id=$1 AND content_file_id=$2 AND preview_file_id=$3),
 EXISTS(SELECT FROM document d JOIN file f ON f.owner_entity_id=d.id AND f.id=d.preview_file_id
   WHERE d.id=$4 AND d.preview_file_id=$6)`, item, content, preview, other, retiredHash[:], shared).Scan(&retained, &pointers, &otherRef))
	require.Equal(t, 1, retained, "the deleted asset leaves its blob")
	require.True(t, pointers, "content and preview pointers are unchanged")
	require.True(t, otherRef, "the other live owner keeps its paired preview and reference")
}
