package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func TestWOPIAccessChangeAfterRestart(t *testing.T) {
	ctx := t.Context()
	pool := testkitPool(t)
	owner, reader, editor := uploadingUser(t, pool), uploadingUser(t, pool), uploadingUser(t, pool)
	root := t.TempDir()
	port := fileContainerEnv(t, pool, root, t.TempDir())
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	var space, document uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Office files',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "office-"+uuid.NewString(), owner).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Office notes',NULL,NULL,$2,'office_text'),'office_text','standalone'
 RETURNING id`, space, owner).Scan(&document))
	const officeMIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	file := plantLegacyRepairFile(t, pool, document, target, "notes.docx", officeMIME, previewOfficeBytes(t, "original"), true)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, document, file)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, document, file) // a content file's owner is its document
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view)
 VALUES(500000,'identity','exact',$1,'direct'),(500001,'identity','exact',$2,'direct'),(500002,'identity','exact',$3,'direct')`, reader, editor, owner)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES
 (500000,$1,500000,'READ',false),(500001,$1,500001,'READ',false),
 (500002,$1,500001,'UPDATE_CONTENT',false),(500003,$1,500002,'UPDATE_CONTENT',false)`, document)
	require.NoError(t, err)

	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	routes := chi.NewRouter()
	var updates, rechecks, readRechecks atomic.Int32
	routes.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/internal/authz/entity" {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				switch {
				case strings.Contains(string(raw), `"privilege":"UPDATE_CONTENT"`):
					rechecks.Add(1)
				case strings.Contains(string(raw), `"privilege":"READ"`):
					readRechecks.Add(1)
				default:
					assert.Contains(t, string(raw), `"privilege":"UPDATE"`)
					updates.Add(1)
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
			}
			next.ServeHTTP(w, r)
		})
	})
	httpadapter.EntityCheckRoutes(routes, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}})
	// core reuses a file verdict; here it outlives the whole test
	httpadapter.AuthzCheckRoutes(routes, &app.FileAccessService{Repository: store, TTL: time.Hour},
		func(next http.Handler) http.Handler { return next })
	routes.Post(httpadapter.LiveAccessRoute(system, store.LiveAccess))
	t.Setenv("CORE_INTERNAL_URL", "http://"+startCore(t, routes))
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hosting/discovery" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `<wopi-discovery><net-zone name="external-https"><app name="Writer">
 <action name="edit" ext="docx" urlsrc="https://collabora.test/edit"/>
 <action name="view" ext="docx" urlsrc="https://collabora.test/view"/>
 </app></net-zone></wopi-discovery>`)
	}))
	t.Cleanup(discovery.Close)
	t.Setenv("WOPI_COLLABORA_URL", discovery.URL)
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "access-change-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")

	callback := func(t *testing.T, base, method, suffix, token, override string) int {
		t.Helper()
		address := base + "/wopi/files/" + file.String() + suffix + "?access_token=" + url.QueryEscape(token)
		req, err := http.NewRequestWithContext(t.Context(), method, address, bytes.NewReader(previewOfficeBytes(t, "saved")))
		require.NoError(t, err)
		req.Header.Set("X-WOPI-Override", override)
		status, _ := wopiTestResponse(t, req)
		return status
	}

	publicIssue := func(t *testing.T, base string, actor uuid.UUID) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/wopi/token",
			strings.NewReader(`{"documentId":"`+file.String()+`"}`))
		require.NoError(t, err)
		req.Header.Set("X-Alkemio-Actor-Id", actor.String())
		return wopiTestResponse(t, req)
	}

	var viewed, written, readOnly, surviving app.WOPIToken
	t.Run("before restart", func(t *testing.T) {
		base := serveFileTestContainer(t, port)
		issuer := httpadapter.NewWOPIEditorClient("http://" + os.Getenv("FILE_INTERNAL_ADDRESS"))
		issue := func(actor uuid.UUID, write bool) app.WOPIToken {
			token, err := issuer.IssueToken(t.Context(), app.WOPITokenRequest{Actor: actor, File: file, Editable: write})
			require.NoError(t, err)
			return token
		}
		viewed, written, readOnly, surviving = issue(reader, false), issue(editor, true), issue(editor, false), issue(owner, true)
		require.EqualValues(t, 2, rechecks.Load(), "each editable token is re-checked once, when issued")
		require.EqualValues(t, 2, readRechecks.Load(), "so is each read-only token")
		status, body := publicIssue(t, base, reader) // leaves core holding the reader's file verdict
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, http.StatusOK, callback(t, base, http.MethodGet, "", viewed.AccessToken, ""))
		require.Equal(t, http.StatusOK, callback(t, base, http.MethodPost, "/contents", written.AccessToken, ""))
		require.Zero(t, updates.Load(), "PutFile uses the admitted token mode")
		require.Equal(t, http.StatusOK, callback(t, base, http.MethodPost, "", surviving.AccessToken, "RENAME_FILE"))
		require.EqualValues(t, 1, updates.Load(), "rename checks UPDATE once")
	})

	_, err = pool.Exec(ctx, `DELETE FROM grant_rule WHERE id IN (500000,500002,500003)`)
	require.NoError(t, err)
	broker, err := nats.Connect(ctx, config.IntegrationNATSURL(), zap.NewNop())
	require.NoError(t, err)
	defer func() { _ = broker.Close(ctx) }()
	require.NoError(t, broker.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: nats.AccessChangedKind,
		AggregateID: document, Payload: []byte(`{"scope":"subtree"}`), CreatedAt: time.Now()}))

	base := serveFileTestContainer(t, port)
	require.Eventually(t, func() bool {
		return callback(t, base, http.MethodGet, "", viewed.AccessToken, "") == http.StatusUnauthorized &&
			callback(t, base, http.MethodGet, "", written.AccessToken, "") == http.StatusUnauthorized
	}, 5*time.Second, 25*time.Millisecond)
	require.Equal(t, http.StatusUnauthorized, callback(t, base, http.MethodPost, "/contents", written.AccessToken, ""))
	require.Equal(t, http.StatusOK, callback(t, base, http.MethodGet, "", readOnly.AccessToken, ""))
	require.Equal(t, http.StatusForbidden, callback(t, base, http.MethodPost, "/contents", readOnly.AccessToken, ""))
	require.Equal(t, http.StatusOK, callback(t, base, http.MethodPost, "/contents", surviving.AccessToken, ""))
	require.EqualValues(t, 1, updates.Load())
	require.EqualValues(t, 3, rechecks.Load(), "PutFile uses the admitted token mode: the third is the public route's write probe")

	// The reader lost access: core still answers the first check from the file verdict it holds, and the re-check of
	// the stored token does not.
	var stored, after int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM access_tokens WHERE actor_id=$1`, reader).Scan(&stored))
	status, body := publicIssue(t, base, reader)
	require.Equal(t, http.StatusForbidden, status, body)
	require.EqualValues(t, 4, readRechecks.Load(), "the first check passed, so the token was stored and re-checked")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM access_tokens WHERE actor_id=$1`, reader).Scan(&after))
	require.Equal(t, stored, after, "the refused token is not kept")
}
