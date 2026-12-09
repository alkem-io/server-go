package main

import (
	"crypto/sha256"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestOpenDocumentForwardsAGuestsOwnName: a guest reader's WOPI token carries the guest's own name, as legacy forwarded the
// guest name to the editor (collabora.document.resolver.queries.ts:115-119).
func TestOpenDocumentForwardsAGuestsOwnName(t *testing.T) {
	unsetDocumentOpen(t)
	container := &fakeFileContainer{status: http.StatusOK, healthy: true}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	f := newDocumentFixture(t)
	var guest, document uuid.UUID
	file, hash := uuid.New(), sha256.Sum256([]byte("public office "+uuid.NewString()))
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `SELECT create_guest_graph('Visiting Reviewer',$1,now()+interval '1 day')`, uuid.NewString()).Scan(&guest); err != nil {
			return err
		}
		if err := tx.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',
 (SELECT parent_id FROM entity WHERE id=$1),NULL,'Public plan',NULL,NULL,$2,'office_text'),'office_text','standalone' RETURNING id`,
			f.publicBoard, f.admin).Scan(&document); err != nil {
			return err
		}
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL session_replication_role=replica`, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true)`, []any{hash[:]}},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'text/plain',1,'plan.txt','{"format":"text/plain","format_version":1}',$4,'attached')`, []any{file, document, hash[:], f.admin}},
			{`UPDATE document SET content_file_id=$1 WHERE id=$2`, []any{file, document}},
		} {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))
	_, codes := f.open(t, guest, document)
	require.Empty(t, codes)
	require.Equal(t, "Visiting Reviewer", container.requests()[0]["actorName"])
}
