package postgres_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestDeleteFileFollowsTheFileVerdict is the deleteFile witness (legacy deleteDocument):
// the creator deletes their own file without FILE_DELETE and a FILE_DELETE holder on the bucket's
// owner deletes another's; a reader who is neither is refused and one who cannot read the file sees it absent; every
// reference is detached, the file row is deleted, and the blob stays. A chat
// attachment is refused and a document's content is absent; a deleted file is absent.
func TestDeleteFileFollowsTheFileVerdict(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	users := publicationUsers(t, pool, 4)
	admin, creator, reader, outsider := users[0], users[1], users[2], users[3]
	var space uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Files','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "files-"+uuid.NewString(), admin).Scan(&space); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'member'),($2,$3,'member')`, creator, reader, space)
		return err
	}))
	planted := func(content string, references ...string) uuid.UUID {
		t.Helper()
		file, hash := uuid.New(), sha256.Sum256([]byte(content))
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO storage_target(name,kind,endpoint) VALUES('only','fs','/only') ON CONFLICT DO NOTHING`)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true) ON CONFLICT DO NOTHING`,
				hash[:], postgres.BlobNameForTest(content)); err != nil {
				return err
			}
			if _, err = tx.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'application/pdf',1,'upload.pdf','{"format":"application/pdf","format_version":1}',$4,'attached')`,
				file, space, hash[:], creator); err != nil {
				return err
			}
			for _, slot := range references {
				// each concept's own reference plus the file's owner, which the file read permission reads
				statements := []string{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`}
				switch slot {
				case "gallery":
					statements = append(statements, `INSERT INTO gallery_item(owner_entity_id,file_id) VALUES($1,$2)`)
				case "message":
					statements = append(statements, `INSERT INTO message(scope_id,origin_server_ts,kind_id,payload,media_file_id,media_locator_id)
 VALUES($1,1,gen_random_uuid(),'{}',$2,gen_random_uuid())`)
				}
				for _, statement := range statements {
					if _, err = tx.Exec(t.Context(), statement, space, file); err != nil {
						return err
					}
				}
			}
			return nil
		}))
		return file
	}
	as := func(actor uuid.UUID) context.Context {
		return app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	}
	deletes := &app.FileDeleteService{Repository: store}
	// The file row, with its owner column, is deleted. Its blob stays.
	state := func(file uuid.UUID, content string) (int, int, bool) {
		t.Helper()
		hash := sha256.Sum256([]byte(content))
		var rows, references int
		var retained bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM file WHERE id=$1),(SELECT count(owner_entity_id) FROM file WHERE id=$1),
 (EXISTS(SELECT FROM blob WHERE content_hash=$2 AND committed))`, file, hash[:]).Scan(&rows, &references, &retained))
		return rows, references, retained
	}

	ownContent := "own " + uuid.NewString()
	own := planted(ownContent, "attachment", "gallery")
	_, err := deletes.Delete(as(reader), own)
	require.ErrorIs(t, err, domain.ErrForbidden, "a reader who is neither creator nor FILE_DELETE holder")
	_, err = deletes.Delete(as(outsider), own)
	require.ErrorIs(t, err, domain.ErrNotFound, "a caller who cannot read the file sees it absent")
	deletion, err := deletes.Delete(as(creator), own)
	require.NoError(t, err, "the creator deletes their own file without FILE_DELETE")
	require.Equal(t, app.FileDeletion{File: own, Parent: space}, deletion)
	rows, references, retained := state(own, ownContent)
	require.Equal(t, []any{0, 0, true}, []any{rows, references, retained}, "references detached, the row deleted, the blob retained")
	_, err = deletes.Delete(as(creator), own)
	require.ErrorIs(t, err, domain.ErrNotFound, "a deleted file is absent")

	_, err = deletes.Delete(as(admin), planted("administered "+uuid.NewString(), "attachment"))
	require.NoError(t, err, "a FILE_DELETE holder on the bucket's owner deletes another's file")

	shared := "shared " + uuid.NewString()
	first, second := planted(shared, "attachment"), planted(shared, "attachment")
	_, err = deletes.Delete(as(creator), first)
	require.NoError(t, err)
	_, _, retained = state(first, shared)
	require.True(t, retained, "the shared blob stays")
	_, err = deletes.Delete(as(creator), second)
	require.NoError(t, err)
	_, _, retained = state(second, shared)
	require.True(t, retained, "the blob stays after the last file row is deleted")

	chat := planted("chat "+uuid.NewString(), "message")
	_, err = deletes.Delete(as(creator), chat)
	require.ErrorIs(t, err, domain.ErrForbidden, "a chat attachment's lifecycle belongs to media retirement")
	content := planted("content " + uuid.NewString())
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id) VALUES(gen_random_uuid(),'office_text','`+content.String()+`')`)
		return err
	}))
	_, err = deletes.Delete(as(admin), content)
	require.ErrorIs(t, err, domain.ErrNotFound, "a document's content is not a user-facing file")
	_, err = deletes.Delete(as(admin), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// TestDeletingAFileClearsEveryConceptsOwnReference: FILE REFERENCES (remove clears both) and REFERENCED FILES CANNOT BE
// DELETED: deleting a file that a profile slot, a gallery item, a document's preview and a link name, with WOPI tokens issued
// for the same file, clears each of those in the deletion's transaction and deletes the file.
func TestDeletingAFileClearsEveryConceptsOwnReference(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	creator := publicationUsers(t, pool, 1)[0]
	file, document := uuid.New(), uuid.New()
	hash := sha256.Sum256([]byte("everywhere " + uuid.NewString()))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL session_replication_role=replica`, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, []any{hash[:], postgres.BlobNameForTest(file.String())}},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'image/png',1,'i.png','{"format":"image/png","format_version":1}',$2,'attached')`, []any{file, creator, hash[:]}},
			{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, []any{creator, file}},
			{`UPDATE profile SET avatar_file_id=$2,avatar_alt='me',card_file_id=$2 WHERE entity_id=$1`, []any{creator, file}},
			{`INSERT INTO gallery_item(owner_entity_id,file_id,alt) VALUES($1,$2,'g')`, []any{creator, file}},
			{`INSERT INTO document(id,doc_type,preview_file_id) VALUES($1,'office_text',$2)`, []any{document, file}},
			{`INSERT INTO link(owner_entity_id,role,uri,title,file_id) VALUES($1,public.link_protocol_role('reference'),'https://example.test','Doc',$2)`, []any{creator, file}},
			{`INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at) VALUES($1,$2,$3,'write',now()+interval '1 hour')`, []any{uuid.NewString(), file, creator}},
		} {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	deletion, err := (&app.FileDeleteService{Repository: store}).Delete(app.WithActor(t.Context(), app.ActorContext{Requester: creator, Effective: creator}), file)
	require.NoError(t, err)
	require.Equal(t, file, deletion.File)
	var refs, slots, gallery, previews, links, tokens, rows int
	var alt *string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(owner_entity_id) FROM file WHERE id=$1),
 (SELECT count(*) FROM profile WHERE $1 IN (avatar_file_id,banner_file_id,banner_wide_file_id,card_file_id)),
 (SELECT count(*) FROM gallery_item WHERE file_id=$1),(SELECT count(*) FROM document WHERE preview_file_id=$1),
 (SELECT count(*) FROM link WHERE file_id=$1),(SELECT count(*) FROM access_tokens WHERE file_id=$1),
 (SELECT count(*) FROM file WHERE id=$1),
 (SELECT avatar_alt FROM profile WHERE entity_id=$2)`, file, creator).
		Scan(&refs, &slots, &gallery, &previews, &links, &tokens, &rows, &alt))
	require.Equal(t, []int{0, 0, 0, 0, 0, 0, 0}, []int{refs, slots, gallery, previews, links, tokens, rows},
		"every reference and WOPI token is cleared and the file is deleted")
	require.Nil(t, alt, "a cleared slot loses its alt text with it")
}
