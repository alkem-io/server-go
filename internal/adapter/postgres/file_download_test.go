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

// TestDownloadNamesComeOnlyFromTheOccurrenceCarrier is the witness:
// a gallery item's display name, a plain attachment unnamed, a WOPI document's profile name with its mapped extension, a link's title with a detected
// extension and an attestation subject's name with .pdf; a document whose profile is missing is still the occurrence core
// counts, with no name; two matching carriers are ambiguous, none is absent; no occurrence serves bytes with no name.
func TestDownloadNamesComeOnlyFromTheOccurrenceCarrier(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	hash := sha256.Sum256([]byte("carrier witness " + uuid.NewString()))
	file, attached, document, nameless, linked, twice, attested := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO storage_target(name,kind,endpoint,priority,enabled) VALUES
 ('a-fallback','fs','/fallback',100,true),('z-preferred','fs','/preferred',10,true),
 ('disabled','fs','/disabled',0,false),('pending','fs','/pending',0,true)`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,9,true) RETURNING content_hash),
 r AS (INSERT INTO blob_replica(content_hash,target,state)
 SELECT content_hash,target,state FROM b CROSS JOIN (VALUES
 ('a-fallback','present'),('z-preferred','present'),('disabled','present'),('pending','pending')) AS targets(target,state))
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $3,entity_bucket(platform_id()),content_hash,$4,9,'upload-name.docx','{"format":"x","format_version":1}',
  '00000000-0000-0000-0000-00000000000b','attached' FROM b`, hash[:], postgres.BlobNameForTest("carrier witness"), file, docx)
		if err != nil {
			return err
		}
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, []any{attached, file}},
			{`INSERT INTO gallery_item(owner_entity_id,file_id,display_name) VALUES($1,$2,'Shown name')`, []any{attached, file}},
			{`INSERT INTO document(id,doc_type,content_file_id) VALUES($1,'office_text',$3),($2,'office_text',$3)`, []any{document, nameless, file}},
			{`INSERT INTO profile(entity_id,entity_type,display_name) VALUES($1,'document','Quarterly'),($2,'document','Signed deal')`, []any{document, attested}},
			{`INSERT INTO link(owner_entity_id,role,uri,title,file_id) VALUES($1,gen_random_uuid(),'https://example.test','Agenda',$3),
 ($2,gen_random_uuid(),'https://example.test','One',$3),($2,gen_random_uuid(),'https://example.test','Two',$3)`, []any{linked, twice, file}},
			{`INSERT INTO attestation(kind_id,subject_entity_id,format,payload_file_id) VALUES(gen_random_uuid(),$1,'pades',$2)`, []any{attested, file}},
			{`INSERT INTO link(owner_entity_id,role,uri,file_id) VALUES($1,link_protocol_role('mxc'),'mxc://example.test/mediaId_1',$2)`, []any{attached, file}},
		} {
			if _, err = tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return err
	}))
	download := func(owner uuid.UUID, role string) (app.FileDownload, error) {
		return store.DownloadFile(t.Context(), file, app.FileAccessRequest{Owner: &owner, Slot: &role}, nil)
	}
	type named struct {
		name, extension string
		detect          bool
	}
	for label, tc := range map[string]struct {
		owner uuid.UUID
		role  string
		want  named
	}{
		"gallery item":    {attached, "gallery", named{"Shown name", "", false}},
		"attachment":      {attached, "attachment", named{"", "", false}},
		"wopi document":   {document, "content", named{"Quarterly", ".docx", true}},
		"profileless doc": {nameless, "content", named{"", ".docx", true}},
		"link":            {linked, "link", named{"Agenda", "", true}},
		"attestation":     {attested, "payload", named{"Signed deal", ".pdf", false}},
	} {
		found, err := download(tc.owner, tc.role)
		require.NoError(t, err, label)
		require.Equal(t, tc.want, named{found.Name, found.Extension, found.DetectExtension}, label)
		require.Equal(t, []string{"z-preferred", "a-fallback"}, found.Targets, label)
	}
	_, err := download(twice, "link")
	require.ErrorIs(t, err, app.ErrFileOccurrenceAmbiguous, "two matching carriers never pick a name")
	_, err = download(uuid.New(), "attachment")
	require.ErrorIs(t, err, domain.ErrNotFound)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	system := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	references, err := store.MediaReference(system, "mediaId_1")
	require.NoError(t, err)
	require.Equal(t, []app.MediaReference{{Room: attached, File: file}}, references, "the mxc locator's media id names its room and file")
	references, err = store.MediaReference(system, "mediaId")
	require.NoError(t, err)
	require.Empty(t, references, "the media id matches whole, never a prefix")

	bytesOnly, err := store.DownloadFile(t.Context(), file, app.FileAccessRequest{}, nil)
	require.NoError(t, err)
	require.Empty(t, bytesOnly.Name, "no occurrence, no filename")
	require.Equal(t, "upload-name.docx", bytesOnly.OriginalName)
	require.Equal(t, hash, bytesOnly.Hash)
	revalidated, err := store.DownloadFile(t.Context(), file, app.FileAccessRequest{}, &hash)
	require.NoError(t, err)
	require.Empty(t, revalidated.Targets, "an exact ETag match needs no replicas")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = store.DownloadFile(canceled, file, app.FileAccessRequest{}, nil)
	require.ErrorIs(t, err, context.Canceled)
}
