package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestDeleteDocumentLeavesATombstoneAndPurgesItsContent drives deleteDocument over core's served GraphQL handler: DELETE is
// required; in one transaction the entity becomes a tombstone keeping its identity, attribution and place
// while its content goes, including an unshared preview in the parent's bucket.
// All blobs are retained. The result returns the document's parent.
func TestDeleteDocumentLeavesATombstoneAndPurgesItsContent(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	remove := func(actor, document uuid.UUID) (*uuid.UUID, []string) {
		var data struct {
			DeleteDocument *struct {
				DeletedID uuid.UUID `json:"deletedId"`
				Parent    *struct{ ID uuid.UUID }
			}
		}
		codes := f.call(t, actor, `mutation($id:UUID!){deleteDocument(id:$id){deletedId parent{id}}}`, map[string]any{"id": document}, &data)
		if data.DeleteDocument == nil {
			return nil, codes
		}
		require.Equal(t, document, data.DeleteDocument.DeletedID)
		require.NotNil(t, data.DeleteDocument.Parent)
		return &data.DeleteDocument.Parent.ID, codes
	}
	exists := func(query string, args ...any) bool {
		var found bool
		require.NoError(t, f.pool.QueryRow(t.Context(), query, args...).Scan(&found))
		return found
	}
	retained := func(hash [32]byte) bool {
		var done bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM blob WHERE content_hash=$1 AND committed)`, hash[:]).Scan(&done))
		return done
	}

	// The sheet's files and the board and memo's shared preview lie in the space's bucket.
	sheet, shared, sharer := uuid.New(), sha256.Sum256([]byte("shared "+uuid.NewString())), uuid.New()
	sheetHash := sha256.Sum256([]byte("sheet " + uuid.NewString()))
	preview, previewHash := uuid.New(), sha256.Sum256([]byte("sheet preview "+uuid.NewString()))
	board := uuid.New()
	ownerless := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL session_replication_role=replica`, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true),
 ($2,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true),
 ($3,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true)`, []any{sheetHash[:], shared[:], previewHash[:]}},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state) VALUES
 ($1,$2,$3,'text/csv',1,'sheet.csv','{"format":"text/csv","format_version":1}',$4,'attached'),
 ($5,$6,$7,'image/png',1,'board.png','{"format":"image/png","format_version":1}',$4,'attached'),
 ($8,$2,$7,'image/png',1,'copy.png','{"format":"image/png","format_version":1}',$4,'attached'),
 ($9,$2,$10,'image/png',1,'preview.png','{"format":"image/png","format_version":1}',$4,'attached'),
 ($11,$12,$7,'image/png',1,'shared.png','{"format":"image/png","format_version":1}',$4,'attached')`,
				[]any{sheet, f.space, sheetHash[:], f.admin, board, f.whiteboard, shared[:], sharer, preview, previewHash[:], ownerless, f.office}},
			{`UPDATE document SET content_file_id=$1,preview_file_id=$2 WHERE id=$3`, []any{sheet, preview, f.empty}},
			{`UPDATE document SET preview_file_id=$1 WHERE id IN ($2,$3)`, []any{sharer, f.whiteboard, f.memo}},
			{`UPDATE document SET preview_file_id=$1 WHERE id IN ($2,$3)`, []any{ownerless, f.office, f.publicBoard}},
			{`UPDATE file f SET owner_entity_id=v.owner FROM (VALUES($1::uuid,$2::uuid),($3,$4)) v(owner,id) WHERE f.id=v.id`,
				[]any{f.empty, preview, f.memo, sharer}},
			{`INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at) VALUES
 (gen_random_uuid()::text,$1,$3,'read',now()+interval '1 hour'),(gen_random_uuid()::text,$2,$3,'read',now()+interval '1 hour'),
 (gen_random_uuid()::text,$4,$3,'read',now()+interval '1 hour')`, []any{preview, sharer, f.admin, ownerless}},
		} {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))

	_, codes := remove(f.outsider, f.office)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	_, codes = remove(f.member, f.office)
	require.Equal(t, []string{"FORBIDDEN"}, codes, "a reader without DELETE")
	_, codes = remove(f.admin, f.officePost)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a post is not a document")
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM entity WHERE id=$1)`, f.officePost))

	parent, codes := remove(f.admin, f.office)
	require.Empty(t, codes)
	require.Equal(t, f.officePost, *parent, "the content document's parent is its post")
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM entity WHERE id=$1 AND entity_type='tombstone' AND created_by=$2::uuid
 AND parent_id=$3::uuid AND handle IS NULL)`, f.office, f.admin, f.officePost), "the tombstone keeps identity, attribution and place")
	for _, gone := range []string{`SELECT NOT EXISTS(SELECT 1 FROM document WHERE id=$1)`, `SELECT NOT EXISTS(SELECT 1 FROM profile WHERE entity_id=$1)`,
		`SELECT NOT EXISTS(SELECT 1 FROM entity_fact WHERE entity_id=$1)`} {
		require.True(t, exists(gone, f.office), gone)
	}
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1)`, f.content), "its own bucket's file is gone")
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM file WHERE id=$1 AND bucket_id=$2 AND owner_entity_id IS NULL)
 AND EXISTS(SELECT 1 FROM storage_bucket WHERE entity_id=$2)
 AND EXISTS(SELECT 1 FROM document WHERE id=$3 AND preview_file_id=$1)
 AND EXISTS(SELECT 1 FROM access_tokens WHERE file_id=$1)`, ownerless, f.office, f.publicBoard),
		"the surviving board keeps its ownerless preview, bucket, reference and token")
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM entity WHERE id=$1)`, f.officePost), "the post stays")
	_, codes = remove(f.admin, f.office)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a tombstone is no document")
	requireDocumentDeletionFacts(t, f, f.office, 1)

	// An unpaired content pointer still protects the preview through its foreign key. The whole tombstone rolls back.
	_, err := f.pool.Exec(t.Context(), `UPDATE document SET content_file_id=$1 WHERE id=$2`, preview, f.whiteboard)
	require.NoError(t, err)
	parent, codes = remove(f.admin, f.empty)
	require.Nil(t, parent)
	require.NotEmpty(t, codes)
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM document WHERE id=$1 AND preview_file_id=$2)
 AND EXISTS(SELECT 1 FROM file WHERE id=$2 AND owner_entity_id=$1)
 AND EXISTS(SELECT 1 FROM access_tokens WHERE file_id=$2)`, f.empty, preview), "the preview, reference and token survive a refused delete")
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET content_file_id=NULL WHERE id=$1`, f.whiteboard)
	require.NoError(t, err)

	// Abort the real transaction after its deletion and enqueue callback succeeds.
	originalTx := f.documents.Tx
	f.documents.Tx = abortDocumentDelete{Transactor: originalTx}
	parent, codes = remove(f.admin, f.empty)
	f.documents.Tx = originalTx
	require.Nil(t, parent)
	require.Equal(t, []string{"CONFLICT"}, codes)
	require.True(t, exists(`SELECT EXISTS(SELECT FROM document WHERE id=$1)`, f.empty), "the document survives the rollback")
	requireDocumentDeletionFacts(t, f, f.empty, 0)

	require.True(t, retained(sheetHash))
	parent, codes = remove(f.admin, f.empty)
	require.Empty(t, codes)
	require.Equal(t, f.space, *parent)
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1)`, sheet), "a content file in the space's bucket goes too")
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1)`, preview), "the preview in the parent's bucket is deleted")
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1 AND owner_entity_id IS NOT NULL)`, preview), "the document's preview reference is cleared")
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM access_tokens WHERE file_id=$1)`, preview), "the deleted preview's WOPI tokens are evicted")
	require.True(t, retained(sheetHash), "an unreferenced blob stays")
	require.True(t, retained(previewHash), "the preview's blob stays")
	requireDocumentDeletionFacts(t, f, f.empty, 1)

	parent, codes = remove(f.admin, f.whiteboard)
	require.Empty(t, codes)
	require.Equal(t, f.space, *parent)
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1)`, board))
	require.True(t, exists(`SELECT EXISTS(SELECT 1 FROM file WHERE id=$1 AND owner_entity_id=$2)
 AND EXISTS(SELECT 1 FROM document WHERE id=$2 AND preview_file_id=$1)
 AND EXISTS(SELECT 1 FROM access_tokens WHERE file_id=$1)`, sharer, f.memo), "the memo keeps its shared preview, reference and token")

	_, codes = remove(f.admin, f.publicBoard)
	require.Empty(t, codes)
	require.True(t, exists(`SELECT NOT EXISTS(SELECT 1 FROM file WHERE id=$1)
 AND NOT EXISTS(SELECT 1 FROM access_tokens WHERE file_id=$1)`, ownerless), "the last preview retirement removes its file and token")
	require.True(t, retained(shared), "a shared blob stays")
}

// TestDeletingASignedDocumentTakesItsAttestationsAndCopies: as legacy deleteMemo (memo.service.ts:265), a
// deleted document's attestations go with it in any status, and the signed copies with them, whether the copy lies in the
// document's own bucket or, as an imported one may, in its parent's; a post's retirement does the same; another document's stay.
func TestDeletingASignedDocumentTakesItsAttestationsAndCopies(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	// signed is a valid copy and a pending attempt of document, the copy in bucket.
	signed := func(t *testing.T, document, bucket uuid.UUID, payload string) (file uuid.UUID) {
		t.Helper()
		for _, id := range []uuid.UUID{signedCopy(t, f, f.admin, "valid", 1, []byte(payload)), signedCopy(t, f, f.admin, "pending", 0, nil)} {
			_, err := f.pool.Exec(ctx, `UPDATE attestation SET subject_entity_id=$2 WHERE id=$1`, id, document)
			require.NoError(t, err)
		}
		require.NoError(t, f.pool.QueryRow(ctx, `UPDATE file f SET bucket_id=$2,owner_entity_id=$1 FROM attestation a
 WHERE a.subject_entity_id=$1 AND a.payload_file_id=f.id RETURNING f.id`, document, bucket).Scan(&file))
		return file
	}
	deleteNode := func(t *testing.T, mutation string, id uuid.UUID) {
		t.Helper()
		var data map[string]any
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){`+mutation+`(id:$id){deletedId}}`, map[string]any{"id": id}, &data))
	}
	for _, c := range []struct {
		name, mutation             string
		document, bucket, retiring uuid.UUID
	}{
		{"its own bucket", "deleteDocument", f.memo, f.memo, f.memo},
		{"its parent's bucket", "deleteDocument", f.whiteboard, f.space, f.whiteboard},
		{"its post retired", "deletePost", f.office, f.office, f.officePost},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := signed(t, c.document, c.bucket, c.name)
			other := signed(t, f.empty, f.empty, "other "+c.name)
			var hash []byte
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_hash FROM file WHERE id=$1`, file).Scan(&hash))
			deleteNode(t, c.mutation, c.retiring)
			var attestations, files, blobs, others int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM attestation WHERE subject_entity_id=$1),
 (SELECT count(*) FROM file WHERE id=$2),(SELECT count(*) FROM blob WHERE content_hash=$3 AND committed),
 (SELECT count(*) FROM attestation a JOIN file f ON f.id=a.payload_file_id WHERE a.subject_entity_id=$4 AND f.id=$5)`,
				c.document, file, hash, f.empty, other).Scan(&attestations, &files, &blobs, &others))
			require.Equal(t, []int{0, 0, 1, 1}, []int{attestations, files, blobs, others},
				"no attestation and no copy left, the blob kept, another document's copy untouched")
			_, err := f.pool.Exec(ctx, `DELETE FROM attestation WHERE subject_entity_id=$1`, f.empty)
			require.NoError(t, err)
		})
	}
}

// TestDeletingADocumentAndPublishingItsResultTakeTheAttestationFirst: a deletion and a publication of
// the same attempt meet on the attestation, never on the bucket. Whichever is first, both end and neither deadlocks: after a deletion
// the publication stores nothing, after a publication the deletion takes its file too.
func TestDeletingADocumentAndPublishingItsResultTakeTheAttestationFirst(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('fil3-delete','fs','/fil3') ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	waits := func(t *testing.T, statement string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var waiting bool
			err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
 AND wait_event_type='Lock' AND query LIKE '-- name: '||$1||'%')`, statement).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 10*time.Millisecond, statement)
	}
	for _, c := range []struct {
		name, hold    string // the row the first of the two stops at
		document      uuid.UUID
		deletionFirst bool
	}{
		{"the deletion first", `SELECT 1 FROM entity WHERE id=$1 FOR UPDATE`, f.memo, true},
		{"the publication first", `SELECT 1 FROM storage_bucket WHERE entity_id=$1 FOR UPDATE`, f.whiteboard, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			correlation := "corr-" + c.document.String()
			_, err := f.pool.Exec(ctx, `UPDATE attestation SET subject_entity_id=$2,session=jsonb_build_object('correlationId',$3::text) WHERE id=$1`,
				signedCopy(t, f, f.admin, "pending", 0, nil), c.document, correlation)
			require.NoError(t, err)
			content := []byte("%PDF late " + uuid.NewString())
			hash, name := sha256.Sum256(content), sha256.Sum256(append([]byte("blob-name:"), content...))
			answer, published := make(chan string, 1), make(chan error, 1)
			remove := func() {
				answer <- f.graphql(t, ctx, f.admin, `mutation($id:UUID!){deleteDocument(id:$id){deletedId}}`, map[string]any{"id": c.document}).Body.String()
			}
			publish := func() {
				published <- f.store.PublishSigningResult(app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin}), correlation,
					app.TrustedFileStage{Blob: app.Blob{Name: hex.EncodeToString(name[:]), Hash: hash, Size: int64(len(content))}, MIME: "application/pdf",
						Detected: "application/pdf", Metadata: []byte(`{"format":"application/pdf","format_version":1}`), StagedAt: time.Now(),
						Put: func(context.Context, string, string) error { return nil }, Discard: func() error { return nil }},
					func(file uuid.UUID) []byte {
						return []byte(`{"correlationId":"` + correlation + `","resultFileId":"` + file.String() + `"}`)
					})
			}
			held, err := f.pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = held.Rollback(context.Background()) }() // a failure before its commit must not hold the row
			_, err = held.Exec(ctx, c.hold, c.document)
			require.NoError(t, err)
			if c.deletionFirst {
				go remove()
				waits(t, "TombstoneDocument") // past its attestations
				go publish()
				waits(t, "PublishSigningSession")
			} else {
				go publish()
				waits(t, "InsertLegacyFile") // past the attestation
				go remove()
				waits(t, "DeleteDocumentAttestations")
			}
			require.NoError(t, held.Commit(ctx))
			require.Contains(t, <-answer, `"deletedId":"`+c.document.String()+`"`)
			err = <-published
			if c.deletionFirst {
				require.ErrorIs(t, err, domain.ErrNotFound, "the publication of a deleted attempt matches no row")
			} else {
				require.NoError(t, err)
			}
			var attestations, files int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM attestation WHERE subject_entity_id=$1),
 (SELECT count(*) FROM file WHERE content_hash=$2)`, c.document, hash[:]).Scan(&attestations, &files))
			require.Zero(t, attestations)
			require.Zero(t, files, "the deleted document keeps no signed file")
		})
	}
}

type abortDocumentDelete struct{ app.Transactor }

func (a abortDocumentDelete) WithTx(ctx context.Context, fn func(context.Context, app.Transaction) error) error {
	return a.Transactor.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		return domain.ErrConflict
	})
}

func requireDocumentDeletionFacts(t *testing.T, f *documentFixture, id uuid.UUID, want int) {
	t.Helper()
	var count int
	var payload *string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*),min(payload::text) FROM outbox
 WHERE kind='document.deleted.v1' AND aggregate_id=$1`, id).Scan(&count, &payload))
	require.Equal(t, want, count)
	if want == 1 {
		require.NotNil(t, payload)
		require.JSONEq(t, fmt.Sprintf(`{"document_id":%q,"refs":{"subjects":[%q]}}`, id.String(), id.String()), *payload)
	}
}
