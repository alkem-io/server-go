package coreauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

type oneDocument struct {
	document uuid.UUID
	err      error
}

func (d oneDocument) ContentDocumentOf(context.Context, uuid.UUID) (uuid.UUID, error) {
	return d.document, d.err
}

var theDocument = uuid.MustParse("01a21719-02e0-7d12-8169-2f4bf1278d43")

type asked struct {
	path   string
	body   map[string]string
	cookie string
}

func coreAnswering(t *testing.T, status int, answer string) (*AuthService, *[]asked) {
	t.Helper()
	var calls []asked
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var body map[string]string
		require.NoError(t, json.Unmarshal(raw, &body))
		calls = append(calls, asked{path: r.URL.Path, body: body, cookie: r.Header.Get("Cookie") + r.Header.Get("Authorization")})
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(core.Close)
	service := New(core.URL+"/", time.Second, nil, uuid.Nil)
	service.client = core.Client()
	service.documents = oneDocument{document: theDocument}
	return service, &calls
}

// TestWOPIChecksAskCoresTwoRoutes: a read is the file verdict for the stated actor, or for the anonymous actor when the
// gateway states none; a change is the ordinary verdict on the file's one content document; an anonymous change, a file that
// is not one document's content and core's refusal answer no; core failing or answering garbage is an error, never a yes.
func TestWOPIChecksAskCoresTwoRoutes(t *testing.T) {
	actor := uuid.NewString()
	service, calls := coreAnswering(t, http.StatusOK, `{"allowed":true}`)
	file := uuid.NewString()
	for _, check := range []struct{ actor, privilege string }{{actor, "read"}, {uuid.Nil.String(), "read"}, {actor, "update-content"}, {actor, "update"}} {
		result, err := service.CheckPrivilege(t.Context(), check.actor, check.privilege, file)
		require.NoError(t, err)
		require.True(t, result.Allowed, check)
	}
	require.Equal(t, []asked{
		{"/internal/authz/file", map[string]string{"file": file, "actor": actor}, ""},
		{"/internal/authz/file", map[string]string{"file": file}, ""},
		{"/internal/authz/entity", map[string]string{"entity": theDocument.String(), "privilege": "UPDATE_CONTENT", "actor": actor}, ""},
		{"/internal/authz/entity", map[string]string{"entity": theDocument.String(), "privilege": "UPDATE", "actor": actor}, ""},
	}, *calls)

	for _, privilege := range []string{"update-content", "update"} {
		result, err := service.CheckPrivilege(t.Context(), uuid.Nil.String(), privilege, "file")
		require.NoError(t, err)
		require.False(t, result.Allowed)
	}
	require.Len(t, *calls, 4, "an anonymous change asks nothing")
	service.documents = oneDocument{err: domain.ErrNotFound}
	result, err := service.CheckPrivilege(t.Context(), actor, "update", file)
	require.NoError(t, err)
	require.False(t, result.Allowed, "zero or several content documents refuse")
	result, err = service.CheckPrivilege(t.Context(), actor, "update", "not-a-file-id")
	require.NoError(t, err)
	require.False(t, result.Allowed)
	service.documents = oneDocument{err: errors.New("database down")}
	_, err = service.CheckPrivilege(t.Context(), actor, "update", file)
	require.Error(t, err)
	_, err = service.CheckPrivilege(t.Context(), actor, "delete", "file")
	require.Error(t, err)

	for status, answer := range map[int]string{http.StatusOK: `{"allowed":false}`, http.StatusForbidden: ``} {
		refusing, _ := coreAnswering(t, status, answer)
		result, err := refusing.CheckPrivilege(t.Context(), actor, "read", "file")
		require.NoError(t, err)
		require.False(t, result.Allowed, status)
	}
	for status, answer := range map[int]string{http.StatusOK: `not json`, http.StatusBadRequest: `{"code":"INVALID"}`, http.StatusInternalServerError: ``} {
		failing, _ := coreAnswering(t, status, answer)
		_, err := failing.CheckPrivilege(t.Context(), actor, "read", "file")
		require.Error(t, err, status)
	}
	unreachable := New("http://127.0.0.1:1", time.Second, nil, uuid.Nil)
	_, err = unreachable.CheckPrivilege(t.Context(), actor, "read", "file")
	require.Error(t, err)
	malformed := New("http://core\x7f", time.Second, nil, uuid.Nil)
	_, err = malformed.CheckPrivilege(t.Context(), actor, "read", "file")
	require.Error(t, err)
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"allowed":`))
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(truncated.Close)
	cut := New(truncated.URL, time.Second, nil, uuid.Nil)
	_, err = cut.CheckPrivilege(t.Context(), actor, "read", "file")
	require.Error(t, err, "a truncated answer is never a yes")
}

// TestAChangeOnACallbackFindsItsDocumentOnTheRealStore: a WOPI callback carries its token's actor and no app actor; the
// content document lookup still answers on the real store, so the change is asked of core on the document.
func TestAChangeOnACallbackFindsItsDocumentOnTheRealStore(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	file, document := uuid.New(), uuid.New()
	hash := sha256.Sum256([]byte(file.String()))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO blob(content_hash,name,size,committed) VALUES('\x`+hex.EncodeToString(hash[:])+`','`+hex.EncodeToString(hash[:])+`',1,true);
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata) VALUES('`+file.String()+`',entity_bucket(platform_id()),
  '\x`+hex.EncodeToString(hash[:])+`','application/pdf',1,'f.pdf','{"format":"application/pdf","format_version":1}');
 INSERT INTO document(id,doc_type,content_file_id) VALUES('`+document.String()+`','office_text','`+file.String()+`')`)
		return err
	}))
	service, calls := coreAnswering(t, http.StatusOK, `{"allowed":true}`)
	service.documents, service.system = store, system
	for _, privilege := range []string{"update-content", "update"} {
		result, err := service.CheckPrivilege(t.Context(), uuid.NewString(), privilege, file.String())
		require.NoError(t, err, privilege)
		require.True(t, result.Allowed)
	}
	require.Len(t, *calls, 2)
	require.Equal(t, document.String(), (*calls)[0].body["entity"])
	result, err := service.CheckPrivilege(t.Context(), uuid.NewString(), "update", uuid.NewString())
	require.NoError(t, err)
	require.False(t, result.Allowed, "a file that is no document's content refuses")
}
