package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/wopi"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestReplaceDocumentKeepsTheOfficeFile(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	root := t.TempDir()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('replace-test','fs',$1)`, root)
	require.NoError(t, err)
	blob := func(payload string) []byte {
		t.Helper()
		hash := sha256.Sum256([]byte(payload))
		name := hex.EncodeToString(hash[:])
		path := filepath.Join(root, storage.BlobPath(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(payload), 0o600))
		_, err := f.pool.Exec(t.Context(), `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash
) INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'replace-test','present' FROM b`, hash[:], name, len(payload))
		require.NoError(t, err)
		return hash[:]
	}
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const odtMIME = "application/vnd.oasis.opendocument.text"
	const original = "first body"
	var packageBytes bytes.Buffer
	archive := zip.NewWriter(&packageBytes)
	mimePart, err := archive.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	require.NoError(t, err)
	_, err = mimePart.Write([]byte(odtMIME))
	require.NoError(t, err)
	body, err := archive.Create("content.xml")
	require.NoError(t, err)
	_, err = body.Write([]byte("<document>Replacement text</document>"))
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	replacement := packageBytes.String()
	_, err = f.pool.Exec(t.Context(), `UPDATE file SET content_hash=$2,size=$3 WHERE id=$1`, f.content, blob(original), len(original))
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()-interval '1 hour', updated_at=now()-interval '1 hour' WHERE id=$1`, f.office)
	require.NoError(t, err)

	request := func(actor, owner uuid.UUID, mime string, size int, title *string) (string, []string) {
		t.Helper()
		var data struct{ RequestUpload *struct{ Token string } }
		codes := f.call(t, actor, `mutation($id:UUID!,$mime:String!,$size:Long!,$title:String){
 requestUpload(owner:$id,mime:$mime,size:$size,action:"REPLACE_CONTENT",displayName:$title){token}}`,
			map[string]any{"id": owner, "mime": mime, "size": size, "title": title}, &data)
		if data.RequestUpload == nil {
			return "", codes
		}
		return data.RequestUpload.Token, codes
	}
	checkRequest := func(actor, owner uuid.UUID, mime, code string) {
		t.Helper()
		_, codes := request(actor, owner, mime, len(replacement), nil)
		require.Equal(t, []string{code}, codes)
	}
	checkRequest(f.member, f.office, odtMIME, "FORBIDDEN")
	checkRequest(f.outsider, f.office, odtMIME, "NOT_FOUND")
	checkRequest(f.admin, f.whiteboard, odtMIME, "VALIDATION")
	checkRequest(f.admin, f.empty, odtMIME, "NOT_FOUND")
	checkRequest(f.admin, f.office, "text/csv", "VALIDATION")
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET max_file_size=1 WHERE entity_id=$1`, f.office)
	require.NoError(t, err)
	checkRequest(f.admin, f.office, odtMIME, "VALIDATION")
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET max_file_size=1048576 WHERE entity_id=$1`, f.office)
	require.NoError(t, err)
	var ignored any
	require.Equal(t, []string{"UNAVAILABLE"}, f.call(t, f.admin, `mutation($id:UUID!){
 replaceDocument(id:$id,sourceDocument:$id){id}}`, map[string]any{"id": f.whiteboard}, &ignored))
	// The admin's UNAVAILABLE shows the gate was passed, so these two codes can only come from the gate.
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, `mutation($id:UUID!){
 replaceDocument(id:$id,sourceDocument:$id){id}}`, map[string]any{"id": f.whiteboard}, &ignored), "a reader without UPDATE")
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, `mutation($id:UUID!){
 replaceDocument(id:$id,sourceDocument:$id){id}}`, map[string]any{"id": f.whiteboard}, &ignored), "a caller without READ")
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, `mutation($id:UUID!){
 replaceDocument(id:$id,sourceDocument:$id){id}}`, map[string]any{"id": f.office}, &ignored))
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, `mutation($id:UUID!){
 replaceDocument(id:$id,sourceDocument:$id,file:$id){id}}`, map[string]any{"id": f.office}, &ignored))
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock='editing',wopi_lock_expires_at=now()+interval '30 minutes' WHERE id=$1`, f.office)
	require.NoError(t, err)
	checkRequest(f.admin, f.office, odtMIME, "VALIDATION")
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock_expires_at=now()-interval '1 minute' WHERE id=$1`, f.office)
	require.NoError(t, err)
	invalidTitle := " "
	_, codes := request(f.admin, f.office, odtMIME, len(replacement), &invalidTitle)
	require.Equal(t, []string{"VALIDATION"}, codes)
	title := "Revised Plan"
	grant, codes := request(f.admin, f.office, odtMIME, len(replacement), &title)
	require.Empty(t, codes)
	var keys map[string]ed25519.PublicKey
	require.NoError(t, json.Unmarshal([]byte(coreUploadPublicKeys(t)), &keys))
	verifier, err := httpadapter.NewUploadTokenVerifier(keys)
	require.NoError(t, err)
	claims, err := verifier.VerifyUpload(t.Context(), grant, time.Now())
	require.NoError(t, err)
	require.Equal(t, app.UploadReplaceContent, claims.Action)
	require.Equal(t, f.content, claims.FileID)
	require.Equal(t, f.office, claims.Owner)
	require.Nil(t, claims.Destination)
	require.Equal(t, &title, claims.DisplayName)
	require.Equal(t, []string{odtMIME}, claims.AllowedMIME)

	token := uuid.NewString()
	_, err = f.pool.Exec(t.Context(), `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 VALUES($1,$2,$3,'write',now()+interval '1 hour')`, token, f.content, f.admin)
	require.NoError(t, err)
	files, wopiRoutes, ingest := replacementFileRoutes(t, f, root)
	save := func() (app.UploadedFile, error) {
		return ingest.Ingest(t.Context(), app.FileUpload{UploadClaims: claims, Name: "submitted.odt"}, odtMIME, strings.NewReader(replacement))
	}
	get := func(h http.Handler, path, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		request.Header.Set(middleware.ForwardedActorIDHeader, f.admin.String())
		h.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.Equal(t, want, response.Body.String())
	}
	url := "/api/files/" + f.content.String()
	callback := "/wopi/files/" + f.content.String() + "/contents?access_token=" + token
	get(files, url, original)
	get(wopiRoutes, callback, original)

	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT sum(size) FROM file WHERE bucket_id=$1) WHERE entity_id=$1`, f.office)
	require.NoError(t, err)
	var beforeUpdated, beforeDraft time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT updated_at,draft_expires_at FROM document WHERE id=$1`, f.office).Scan(&beforeUpdated, &beforeDraft))
	wopiSave := httptest.NewRecorder()
	wopiRoutes.ServeHTTP(wopiSave, httptest.NewRequestWithContext(t.Context(), http.MethodPost, callback, strings.NewReader("longer WOPI document bytes")))
	require.Equal(t, http.StatusInsufficientStorage, wopiSave.Code, wopiSave.Body.String())
	require.JSONEq(t, `{"error":"storage_quota_exceeded"}`, wopiSave.Body.String())
	require.Empty(t, wopiSave.Header().Get("X-WOPI-Lock"))
	_, err = save()
	require.ErrorIs(t, err, app.ErrFileQuota, "growth needs quota even with a valid grant")
	get(wopiRoutes, callback, original)
	var version int64
	var afterUpdated, afterDraft time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT content_version,updated_at,draft_expires_at FROM document WHERE id=$1`, f.office).
		Scan(&version, &afterUpdated, &afterDraft))
	require.Zero(t, version)
	require.Equal(t, beforeUpdated, afterUpdated)
	require.Equal(t, beforeDraft, afterDraft)
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=quota_bytes+$2 WHERE entity_id=$1`, f.office, len(replacement)-len(original))
	require.NoError(t, err)

	saved, err := save()
	require.NoError(t, err)
	require.Equal(t, f.content, saved.ID)
	require.False(t, saved.Reused)
	get(files, url, replacement)
	get(wopiRoutes, callback, replacement)
	replay, err := save()
	require.NoError(t, err)
	require.True(t, replay.Reused)
	require.Equal(t, saved.ID, replay.ID)
	require.Equal(t, title, f.displayName(t, f.office))
	require.Equal(t, f.content, f.officeContent(t, f.office).File)
	require.Equal(t, "office_text", f.officeContent(t, f.office).DocType)
	require.Equal(t, odtMIME, f.officeContent(t, f.office).MIME)
	require.Equal(t, "Revised Plan.odt", f.officeContent(t, f.office).Name)

	var same, referenced, renewed, metadata, retainedToken bool
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT d.content_file_id=$2 AND d.content_version=1,
 f.owner_entity_id IS NOT DISTINCT FROM d.id AND f.created_by=$3,
 d.draft_expires_at>now(), f.content_metadata->>'format'=$4,
 EXISTS(SELECT 1 FROM access_tokens WHERE token=$5 AND file_id=$2),
 (SELECT count(*) FROM file WHERE bucket_id=d.id)
 FROM document d JOIN file f ON f.id=d.content_file_id WHERE d.id=$1`, f.office, f.content, f.admin, odtMIME, token).
		Scan(&same, &referenced, &renewed, &metadata, &retainedToken, &rows))
	require.Equal(t, []bool{true, true, true, true, true}, []bool{same, referenced, renewed, metadata, retainedToken})
	require.Equal(t, 1, rows, "the replacement keeps the original file id")
	var newExpiry time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT draft_expires_at FROM document WHERE id=$1", f.office).Scan(&newExpiry))
	require.WithinDuration(t, time.Now().Add(6*time.Hour), newExpiry, time.Minute)
	require.NotEqual(t, docx, saved.MIME)
	var facts []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(kind) FROM outbox WHERE aggregate_id=$1 AND kind IN ($2, $3)`,
		f.office, kind.OfficeReplaced, app.EntityChangedKind).Scan(&facts))
	require.ElementsMatch(t, []string{kind.OfficeReplaced, app.EntityChangedKind}, facts, "one contribution and one search update after the renaming save")
	assertContributionDocuments(t, f.pool, f.store, contributionWitness{"COLLABORA_DOCUMENT_REPLACED", title, f.office, f.space, f.admin})
}

// The WOPI lock lives on the document whose content file the WOPI file is (document.wopi_lock with its expiry and
// acquisition time), each change one compare-and-set on that row, through the mounted WOPI routes (#91). Another lock id
// conflicts and is told the holder, and neither locks nor saves; a refresh and a relock need the current id; an unlock
// clears the row; an expired lock is no lock, and a new one is acquired afresh.
func TestWOPILocksLiveOnTheDocument(t *testing.T) {
	// Serial: unsetDocumentOpen changes the environment.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	token := uuid.NewString()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 VALUES($1,$2,$3,'write',now()+interval '1 hour')`, token, f.content, f.admin)
	require.NoError(t, err)
	_, wopiRoutes, _ := replacementFileRoutes(t, f, t.TempDir())
	file := "/wopi/files/" + f.content.String()
	call := func(path string, headers map[string]string, want int) string {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"?access_token="+token, strings.NewReader("locked out"))
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		wopiRoutes.ServeHTTP(response, request)
		require.Equal(t, want, response.Code, "%v: %s", headers, response.Body)
		return response.Header().Get("X-WOPI-Lock")
	}
	lock := func(override, id string, want int) string {
		t.Helper()
		return call(file, map[string]string{"X-WOPI-Override": override, "X-WOPI-Lock": id}, want)
	}
	held := func() (id string, expires, acquired time.Time) {
		t.Helper()
		var lockID *string
		var until, since *time.Time
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT wopi_lock,wopi_lock_expires_at,wopi_lock_acquired_at FROM document WHERE id=$1`,
			f.office).Scan(&lockID, &until, &since))
		if lockID == nil {
			require.Nil(t, until, "an unlocked document keeps no expiry")
			require.Nil(t, since, "an unlocked document keeps no acquisition time")
			return "", time.Time{}, time.Time{}
		}
		return *lockID, *until, *since
	}
	const window = 30 * time.Minute // the WOPI lock duration

	lock("LOCK", "editor-a", http.StatusOK)
	id, expires, acquired := held()
	require.Equal(t, "editor-a", id)
	require.WithinDuration(t, time.Now().Add(window), expires, time.Minute)
	require.WithinDuration(t, time.Now(), acquired, time.Minute)
	require.Equal(t, "editor-a", lock("LOCK", "editor-b", http.StatusConflict), "another lock id is told the holder")
	require.Equal(t, "editor-a", call(file+"/contents", map[string]string{"X-WOPI-Lock": "editor-b"}, http.StatusConflict), "and may not save")
	var version int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT content_version FROM document WHERE id=$1`, f.office).Scan(&version))
	require.Zero(t, version, "the refused save wrote nothing")
	id, _, _ = held()
	require.Equal(t, "editor-a", id)

	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock_expires_at=now()+interval '1 minute' WHERE id=$1`, f.office)
	require.NoError(t, err)
	require.Equal(t, "editor-a", lock("REFRESH_LOCK", "editor-b", http.StatusConflict))
	lock("REFRESH_LOCK", "editor-a", http.StatusOK)
	_, expires, _ = held()
	require.WithinDuration(t, time.Now().Add(window), expires, time.Minute, "a refresh renews the expiry")

	relock := func(id, old string, want int) string {
		t.Helper()
		return call(file, map[string]string{"X-WOPI-Override": "LOCK", "X-WOPI-Lock": id, "X-WOPI-OldLock": old}, want)
	}
	require.Equal(t, "editor-a", relock("editor-c", "editor-b", http.StatusConflict))
	relock("editor-c", "editor-a", http.StatusOK)
	id, _, _ = held()
	require.Equal(t, "editor-c", id)
	require.Equal(t, "editor-c", lock("UNLOCK", "editor-a", http.StatusConflict))
	lock("UNLOCK", "editor-c", http.StatusOK)
	id, _, _ = held()
	require.Empty(t, id)

	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock='abandoned',wopi_lock_expires_at=now()-interval '1 minute',
 wopi_lock_acquired_at=now()-interval '2 hours' WHERE id=$1`, f.office)
	require.NoError(t, err)
	require.Empty(t, lock("UNLOCK", "abandoned", http.StatusConflict), "an expired lock is no lock")
	lock("LOCK", "editor-d", http.StatusOK)
	id, expires, acquired = held()
	require.Equal(t, "editor-d", id)
	require.WithinDuration(t, time.Now().Add(window), expires, time.Minute)
	require.WithinDuration(t, time.Now(), acquired, time.Minute, "acquired afresh, not inherited from the expired lock")
}

func replacementFileRoutes(t *testing.T, f *documentFixture, root string) (http.Handler, http.Handler, *app.FileIngestService) {
	t.Helper()
	deployment := config.DefaultCorePolicy()
	deployment.Shared.DocumentDraftTTL = 6 * time.Hour
	scope := pgscope.New(f.pool)
	store := postgres.NewStore(scope, deployment)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), scope, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry) // a renaming save enqueues its fact
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	coreRoutes := chi.NewRouter()
	bind := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := app.WithActor(r.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	httpadapter.AuthzCheckRoutes(coreRoutes, &app.FileAccessService{Repository: store}, bind)
	httpadapter.EntityCheckRoutes(coreRoutes, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}})
	coreServer := httptest.NewUnstartedServer(coreRoutes)
	coreServer.Config.Protocols = new(http.Protocols)
	coreServer.Config.Protocols.SetUnencryptedHTTP2(true)
	coreServer.Start()
	t.Cleanup(coreServer.Close)
	core, err := httpadapter.NewFileCoreClient(coreServer.URL, time.Second)
	require.NoError(t, err)
	t.Cleanup(core.Close)
	verdicts, err := fileverdict.NewCoreVerdictClient(core)
	require.NoError(t, err)
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	staging, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	cache, err := storage.NewCache(t.Context(), t.TempDir(), 1<<20, app.FileCachePolicy{}, store)
	require.NoError(t, err)
	logger := zap.NewNop()
	download := &app.FileDownloadService{Verdicts: verdicts, Repository: store, Cache: cache, System: system,
		Targets: map[string]app.BlobStorage{"replace-test": target}}
	ingest := &app.FileIngestService{Contents: store, Publisher: store, Staging: staging, Targets: download.Targets}
	files := chi.NewRouter()
	httpadapter.FileDownloadRoutes(files, download, logger)
	moved := wopi.New(wopi.Deps{Pool: f.pool, Download: download, Ingest: ingest, Documents: store, System: system,
		CoreInternalURL: coreServer.URL, CoreTimeout: time.Second, MaxFileBytes: 1 << 20, Logger: logger})
	return files, moved.Router, ingest
}
