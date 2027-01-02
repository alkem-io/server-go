package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestPublicUploadStoresTheOfficeRTFMediaType(t *testing.T) {
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	base, _ := startFileContainer(t, pool, t.TempDir())
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	uploads := &app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}
	content := []byte(`{\rtf1\ansi An Office upload.}`)
	ticket, err := uploads.Request(ctx, attachmentUploadRequest(owner, "application/rtf", int64(len(content))))
	require.NoError(t, err)
	created := putNamedFile(t, base+ticket.URL, ticket.Token, "application/rtf", `attachment; filename="notes.rtf"`, content)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	require.Equal(t, "application/rtf", created.body["mime"])
	file, err := uuid.Parse(created.body["id"].(string))
	require.NoError(t, err)
	var stored string
	require.NoError(t, pool.QueryRow(ctx, `SELECT mime FROM file WHERE id=$1`, file).Scan(&stored))
	require.Equal(t, "application/rtf", stored)
}

func TestUploadCompletesOfficeReplacementUnderTheExistingFileID(t *testing.T) {
	pool := testkitPool(t)
	actor := uploadingUser(t, pool)
	requester := uploadingUser(t, pool)
	signer := fileEnv(t)
	base, _ := startFileContainer(t, pool, t.TempDir())
	ctx := t.Context()
	const mime = "application/rtf"
	var doc uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Office Plan',NULL,NULL,$1,'office_text'),'office_text','standalone'
 RETURNING id`, actor).Scan(&doc))
	file := uuid.New()
	previous := []byte(`{\rtf1 original}`)
	hash := sha256.Sum256(previous)
	_, err := pool.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $4,$5,b.content_hash,$6,$3,'Office Plan.rtf','{"format":"application/rtf","format_version":1}',$7,'attached' FROM b`,
		hash[:], hex.EncodeToString(hash[:]), len(previous), file, doc, mime, actor)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, doc, file)
	require.NoError(t, err)

	content := []byte(`{\rtf1 A replacement with changed bytes.}`)
	title := "Revised Office Plan"
	claims := app.UploadClaims{Action: app.UploadReplaceContent, Owner: doc, Bucket: doc, FileID: file, DisplayName: &title,
		Effective: actor, Attributed: actor, Requester: requester, MaxSize: 4096, AllowedMIME: []string{mime}}
	grant, err := signer.SignUpload(ctx, claims, time.Now())
	require.NoError(t, err)
	expired, err := signer.SignUpload(ctx, claims, time.Now().Add(-2*app.UploadTokenTTL))
	require.NoError(t, err)
	url := base + "/api/storage/" + doc.String() + "/files"
	require.Equal(t, http.StatusUnauthorized, putFile(t, url, expired, mime, content).status)
	foreign := base + "/api/storage/" + actor.String() + "/files"
	require.Equal(t, http.StatusForbidden, putFile(t, foreign, grant, mime, content).status)
	for _, otherTarget := range []struct{ owner, file uuid.UUID }{
		{doc, uuid.New()},
		{uuid.New(), file},
	} {
		wrong := claims
		wrong.Owner, wrong.FileID = otherTarget.owner, otherTarget.file
		wrongGrant, err := signer.SignUpload(ctx, wrong, time.Now())
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, putFile(t, url, wrongGrant, mime, content).status)
	}

	_, err = pool.Exec(ctx, `UPDATE document SET wopi_lock='editor lock',wopi_lock_expires_at=now()+interval '2 minutes' WHERE id=$1`, doc)
	require.NoError(t, err)
	locked := putFile(t, url, grant, mime, content)
	require.Equal(t, http.StatusConflict, locked.status, locked.body)
	require.Equal(t, "document_locked", locked.body["error"])
	var version int64
	var stored []byte
	var name string
	require.NoError(t, pool.QueryRow(ctx, `SELECT content_version,content_hash,p.display_name FROM document d JOIN file f ON f.id=d.content_file_id
 JOIN profile p ON p.entity_id=d.id WHERE d.id=$1 AND f.id=$2`, doc, file).Scan(&version, &stored, &name))
	require.Equal(t, "Office Plan", name, "a locked replacement does not rename the document")
	require.Zero(t, version)
	require.Equal(t, hash[:], stored)
	_, err = pool.Exec(ctx, `UPDATE document SET wopi_lock=NULL,wopi_lock_expires_at=NULL WHERE id=$1`, doc)
	require.NoError(t, err)

	empty := putFile(t, url, grant, mime, nil)
	require.Equal(t, http.StatusBadRequest, empty.status, empty.body)
	require.Equal(t, "empty_content", empty.body["error"])
	updated := putFile(t, url, grant, mime, content)
	require.Equal(t, http.StatusOK, updated.status, updated.body)
	require.Equal(t, file.String(), updated.body["id"])
	require.Equal(t, false, updated.body["reused"])
	replayed := putFile(t, url, grant, mime, content)
	require.Equal(t, http.StatusOK, replayed.status, replayed.body)
	require.Equal(t, true, replayed.body["reused"])
	require.Equal(t, updated.body["id"], replayed.body["id"])
	readNames := func() (displayName, fileName string, version int64, rows int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.content_version, (SELECT count(*) FROM file WHERE bucket_id=d.id),
 p.display_name,f.name FROM document d JOIN profile p ON p.entity_id=d.id JOIN file f ON f.id=d.content_file_id
 WHERE d.id=$1 AND f.id=$2`, doc, file).Scan(&version, &rows, &displayName, &fileName))
		return displayName, fileName, version, rows
	}
	displayName, fileName, version, rows := readNames()
	require.Equal(t, title, displayName)
	require.EqualValues(t, 1, version)
	require.Equal(t, 1, rows)
	code, _, actual := fetch(t, base+"/api/files/"+file.String())
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, content, actual)

	revised := []byte(`{\rtf1 New bytes under the same unexpired grant.}`)
	repeatedSave := putFile(t, url, grant, mime, revised)
	require.Equal(t, http.StatusOK, repeatedSave.status, repeatedSave.body)
	require.Equal(t, file.String(), repeatedSave.body["id"])
	require.Equal(t, false, repeatedSave.body["reused"])
	_, _, version, rows = readNames()
	require.EqualValues(t, 2, version)
	require.Equal(t, 1, rows)
	code, _, actual = fetch(t, base+"/api/files/"+file.String())
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, revised, actual)

	claims.DisplayName = nil
	keepName, err := signer.SignUpload(ctx, claims, time.Now())
	require.NoError(t, err)
	saved := putFile(t, url, keepName, mime, []byte(`{\rtf1 A replacement without a new title.}`))
	require.Equal(t, http.StatusOK, saved.status, saved.body)
	require.Equal(t, file.String(), saved.body["id"])
	nextDisplayName, nextFileName, version, rows := readNames()
	require.Equal(t, displayName, nextDisplayName)
	require.Equal(t, fileName, nextFileName)
	require.EqualValues(t, 3, version)
	require.Equal(t, 1, rows)
	var replaces int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND aggregate_id=$2
 AND payload#>>'{attribution,effective}'=$3::uuid::text
 AND payload#>>'{attribution,initiator}'=$4::uuid::text`, kind.OfficeReplaced, doc, actor, requester).Scan(&replaces))
	require.Equal(t, 3, replaces, "only the three completed replacements retain the delegated attribution")
}
