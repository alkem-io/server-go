package postgres_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func publicationUsers(t *testing.T, pool *pgxpool.Pool, count int) []uuid.UUID {
	t.Helper()
	users := make([]uuid.UUID, count)
	for i := range users {
		name := "upload-" + uuid.NewString()
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Upload','Actor','Upload Actor')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&users[i])
		}))
	}
	return users
}

func publicationOf(owner, actor uuid.UUID, content []byte, name string) app.FilePublication {
	hash := sha256.Sum256(content)
	return app.FilePublication{
		Upload: app.FileUpload{UploadClaims: app.UploadClaims{FileID: uuid.New(), Bucket: owner, Owner: owner, Requester: actor, Effective: actor, Attributed: actor,
			Action: app.UploadStageMedia, Purpose: app.MatrixUploadPurpose}, Name: name},
		Blob: app.Blob{Name: postgres.BlobNameForTest(string(content)), Hash: hash, Size: int64(len(content))}, MIME: "application/pdf",
		Metadata: []byte(`{"format":"application/pdf","format_version":1}`), StagedAt: time.Now()}
}

func TestPublishFileWritesTheTicketIDOnTheFirstAcceptingTarget(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	users := publicationUsers(t, pool, 2)
	owner := users[0]
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('up-a','fs','/a',10),('up-b','fs','/b',20)`)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	accept := func(context.Context, string, string) error { return nil }
	blobState := func(hash [32]byte) (bool, map[string]string) {
		t.Helper()
		var committed bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT committed FROM blob WHERE content_hash=$1`, hash[:]).Scan(&committed))
		rows, err := pool.Query(t.Context(), `SELECT target,state FROM blob_replica WHERE content_hash=$1`, hash[:])
		require.NoError(t, err)
		states := map[string]string{}
		for rows.Next() {
			var target, state string
			require.NoError(t, rows.Scan(&target, &state))
			states[target] = state
		}
		require.NoError(t, rows.Err())
		return committed, states
	}

	publication := publicationOf(owner, owner, []byte("upload "+uuid.NewString()), "witness.txt")
	var tried []string
	first, err := store.PublishFile(ctx, publication, func(_ context.Context, target, _ string) error {
		tried = append(tried, target)
		if target == "up-a" {
			return errors.New("target down")
		}
		return nil
	})
	require.NoError(t, err)
	require.False(t, first.Reused)
	require.Equal(t, publication.Upload.FileID, first.ID)
	require.Equal(t, []string{"up-a", "up-b"}, tried, "targets are tried in read order until one accepts")
	committed, states := blobState(publication.Blob.Hash)
	require.True(t, committed)
	require.Equal(t, map[string]string{"up-a": "pending", "up-b": "present"}, states, "the accepting target is present, the fan-out fills the rest")
	var attempts []int32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(attempts ORDER BY target) FROM blob_replica WHERE content_hash=$1`, publication.Blob.Hash[:]).Scan(&attempts))
	require.Equal(t, []int32{1, 1}, attempts, "each started put records its attempt")
	again, err := store.ReplayUpload(ctx, publication.Upload)
	require.NoError(t, err)
	require.Equal(t, app.UploadedFile{ID: first.ID, Hash: publication.Blob.Hash, Size: publication.Blob.Size, MIME: "application/pdf", Reused: true}, again)
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, publication.Upload.FileID).Scan(&rows))
	require.Equal(t, 1, rows, "a ticket retry is charged once")

	twin := publicationOf(owner, owner, nil, "twin.txt")
	twin.Blob = publication.Blob
	second, err := store.PublishFile(ctx, twin, accept)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID, "equal bytes under a second ticket are a second row on the shared blob")

	stranger := users[1]
	wrongOwner := publication.Upload
	wrongOwner.Owner = stranger
	unrelated, err := store.ReplayUpload(ctx, wrongOwner)
	require.NoError(t, err)
	require.False(t, unrelated.Reused, "the ticket cannot replay under a different bucket owner")
	_, err = store.ReplayUpload(app.WithActor(ctx, app.ActorContext{Requester: stranger, Effective: stranger}), publication.Upload)
	require.ErrorIs(t, err, domain.ErrForbidden, "the actor pair must match the ticket")
	elsewhere := publicationOf(owner, owner, []byte("elsewhere "+uuid.NewString()), "elsewhere.pdf")
	elsewhere.Upload.Bucket = stranger
	_, err = store.PublishFile(ctx, elsewhere, accept)
	require.ErrorIs(t, err, domain.ErrNotFound, "a grant on the owner never charges another bucket")

	malformed := publicationOf(owner, owner, []byte("malformed metadata "+uuid.NewString()), "bad.pdf")
	malformed.Metadata = []byte(`null`)
	_, err = store.PublishFile(ctx, malformed, accept)
	require.ErrorIs(t, err, domain.ErrInvalid)

	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT sum(size) FROM file WHERE bucket_id=$1) WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	over := publicationOf(owner, owner, []byte("over quota "+uuid.NewString()), "over.txt")
	_, err = store.PublishFile(ctx, over, accept)
	require.ErrorIs(t, err, app.ErrFileQuota)
	committed, states = blobState(over.Blob.Hash)
	require.False(t, committed, "a failed quota leaves the prepared blob tracked")
	require.Len(t, states, 2)

	mismatched := publicationOf(owner, stranger, []byte("wrong pair "+uuid.NewString()), "wrong.pdf")
	_, err = store.PublishFile(ctx, mismatched, accept)
	require.ErrorIs(t, err, domain.ErrForbidden)
	missingOwner := publicationOf(owner, owner, []byte("missing owner "+uuid.NewString()), "owner.pdf")
	missingOwner.Upload.Owner = uuid.Nil
	_, err = store.PublishFile(ctx, missingOwner, accept)
	require.ErrorIs(t, err, domain.ErrInvalid)

	_, err = store.ReplayUpload(ctx, missingOwner.Upload)
	require.ErrorIs(t, err, domain.ErrInvalid)

	unknown := publicationOf(owner, owner, []byte("unknown action"), "unknown.pdf")
	unknown.Upload.Action = "unknown"
	_, err = store.PublishFile(ctx, unknown, accept)
	require.ErrorIs(t, err, domain.ErrInvalid)

	stale := publicationOf(owner, owner, []byte("stale "+uuid.NewString()), "stale.txt")
	stale.StagedAt = time.Now().Add(-25 * time.Hour)
	_, err = store.PublishFile(ctx, stale, accept)
	require.ErrorIs(t, err, app.ErrStageDeadline, "a stage older than the declared grace is not published")

	unstored := publicationOf(owner, owner, []byte("no target "+uuid.NewString()), "lost.txt")
	_, err = store.PublishFile(ctx, unstored, func(context.Context, string, string) error { return errors.New("down") })
	require.ErrorIs(t, err, app.ErrNoStorageTarget)
	var files int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, unstored.Upload.FileID).Scan(&files))
	require.Zero(t, files)

	cancelled, cancel := context.WithCancel(ctx)
	_, err = store.PublishFile(cancelled, publicationOf(owner, owner, []byte("cancelled "+uuid.NewString()), "c.txt"),
		func(context.Context, string, string) error { cancel(); return errors.New("aborted") })
	require.ErrorIs(t, err, context.Canceled)

	_, err = pool.Exec(ctx, `ALTER TABLE file RENAME COLUMN mime TO refused_mime`)
	require.NoError(t, err)
	_, err = store.ReplayUpload(ctx, publication.Upload)
	require.ErrorContains(t, err, "mime")
	_, err = pool.Exec(ctx, `ALTER TABLE file RENAME COLUMN refused_mime TO mime`)
	require.NoError(t, err)
}

// TestPublishFileLeavesNoRowWhenAnyStepFails forces each step of the publication protocol to fail in its own database: the
// upload returns the failure and writes no file row.
func TestPublishFileLeavesNoRowWhenAnyStepFails(t *testing.T) {
	t.Parallel()
	for _, step := range []struct {
		name, sabotage string
	}{
		{"blob preparation", `ALTER TABLE blob ADD CONSTRAINT refuse_blob CHECK (size<0) NOT VALID`},
		{"attempt at put start", `ALTER TABLE blob_replica ADD CONSTRAINT refuse_attempt CHECK (attempts=0) NOT VALID`},
		{"stage deadline", `ALTER TABLE entity_type_config RENAME COLUMN file_staging_grace_seconds TO refused_grace`},
		{"bucket quota", `ALTER TABLE storage_bucket RENAME COLUMN quota_bytes TO refused_quota`},
		{"file row", `ALTER TABLE file ADD CONSTRAINT refuse_file CHECK (size<0) NOT VALID`},
		{"blob commit", `ALTER TABLE blob ADD CONSTRAINT refuse_commit CHECK (NOT committed) NOT VALID`},
	} {
		t.Run(step.name, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
			owner := publicationUsers(t, pool, 1)[0]
			_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('fault','fs','/fault')`)
			require.NoError(t, err)
			publication := publicationOf(owner, owner, []byte("fault "+uuid.NewString()), "fault.pdf")
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
			accept := func(context.Context, string, string) error { return nil }
			_, err = pool.Exec(t.Context(), step.sabotage)
			require.NoError(t, err)
			_, err = store.PublishFile(ctx, publication, accept)
			require.Error(t, err)
			var rows int
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, publication.Upload.FileID).Scan(&rows))
			require.Zero(t, rows)
		})
	}
}

func TestConcurrentPublishesOfOneTicketReturnTheWinner(t *testing.T) {
	t.Parallel()
	for _, atLimit := range []bool{false, true} {
		name := "primary key conflict"
		if atLimit {
			name = "winner fills quota"
		}
		t.Run(name, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
			owner := publicationUsers(t, pool, 1)[0]
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
			first := publicationOf(owner, owner, []byte("first"), "file.pdf")
			retry := publicationOf(owner, owner, []byte("retry"), "other.pdf")
			retry.Upload.FileID = first.Upload.FileID
			_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('race','fs','/race')`)
			require.NoError(t, err)
			if atLimit {
				_, err := pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=$2 WHERE entity_id=$1`, owner, first.Blob.Size)
				require.NoError(t, err)
			}
			type response struct {
				file app.UploadedFile
				err  error
			}
			retryAtTarget, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			done := make(chan response, 1)
			go func() {
				file, err := store.PublishFile(ctx, retry, func(context.Context, string, string) error {
					close(retryAtTarget)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
						return nil
					}
				})
				done <- response{file, err}
			}()
			select {
			case early := <-done:
				t.Fatalf("retry did not reach storage: %v", early.err)
			case <-retryAtTarget:
			}
			winner, err := store.PublishFile(ctx, first, func(context.Context, string, string) error { return nil })
			require.NoError(t, err)
			require.False(t, winner.Reused)
			release <- struct{}{}
			aliased := <-done
			require.NoError(t, aliased.err)
			winner.Reused = true
			require.Equal(t, winner, aliased.file)
			var count int
			var used int64
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),sum(size)::bigint FROM file WHERE bucket_id=$1`, owner).Scan(&count, &used))
			require.Equal(t, 1, count)
			require.Equal(t, first.Blob.Size, used)
		})
	}
}

func TestFileBucketLimitsReadTheLedger(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	owner := publicationUsers(t, pool, 1)[0]
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	limits, err := store.FileBucketLimits(ctx, owner)
	require.NoError(t, err)
	require.Positive(t, limits.MaxSize)
	_, err = store.FileBucketLimits(ctx, uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
}
