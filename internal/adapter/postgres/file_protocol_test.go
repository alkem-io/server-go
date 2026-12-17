package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestFileArtifactMetadata(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	tx := f.begin(t, ctx)
	defer func() { _ = tx.Rollback(context.Background()) }()
	actor := f.actors[0]
	bucket := actor
	var id uuid.UUID
	label := uuid.NewString()
	require.NoError(t, tx.QueryRow(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256(convert_to($1,'UTF8')),$4,1,true) RETURNING content_hash) INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by) SELECT $2,content_hash,'APPLICATION/PDF',1,'PDF','{"format":"application/pdf","format_version":1}',$3 FROM b RETURNING id`, label, bucket, actor, BlobNameForTest(label)).Scan(&id))
	var format string
	var version int
	require.NoError(t, tx.QueryRow(ctx, `SELECT content_metadata->>'format',(content_metadata->>'format_version')::int FROM file WHERE id=$1`, id).Scan(&format, &version))
	require.Equal(t, "application/pdf", format)
	require.Equal(t, 1, version)
	for _, metadata := range []string{`{"format":"UPPER","format_version":1}`, `{"format":"image/svg+xml","format_version":0}`, `{"format":"yjs","format_version":1.5}`, `{"format":"yjs"}`, `{"format":null,"format_version":1}`} {
		probe, err := tx.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = probe.Rollback(context.Background()) })
		_, err = probe.Exec(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by) SELECT bucket_id,content_hash,mime,size,name,$2::jsonb,created_by FROM file WHERE id=$1`, id, metadata)
		var violation *pgconn.PgError
		require.ErrorAs(t, err, &violation)
		require.Equal(t, "23514", violation.Code)
		require.Equal(t, "file_content_metadata_check", violation.ConstraintName)
		require.NoError(t, probe.Rollback(ctx))
	}
	for _, metadata := range []string{`{"format":"yjs","format_version":1}`, `{"format":"application/pdf","format_version":2}`} {
		probe, err := tx.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = probe.Rollback(context.Background()) })
		_, err = probe.Exec(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by) SELECT bucket_id,content_hash,mime,size,name,$2::jsonb,created_by FROM file WHERE id=$1 ON CONFLICT DO NOTHING`, id, metadata)
		require.NoError(t, err)
		require.NoError(t, probe.Rollback(ctx))
	}
	var valid bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT artifact_format_valid('{"format":"image/svg+xml","format_version":1}')`).Scan(&valid))
	require.True(t, valid)
}
