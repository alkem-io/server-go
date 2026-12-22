package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const (
	wopiTestCallbackHost = "callbacks.example.test"
	wopiTestCallbackURL  = "https://" + wopiTestCallbackHost
)

type mountedWOPI struct {
	base          string
	actor, file   uuid.UUID
	issuer        *httpadapter.WOPIEditorClient
	pool          *pgxpool.Pool
	initial       *rsa.PrivateKey
	signing       atomic.Pointer[rsa.PrivateKey]
	discoveryDown atomic.Bool
	fetches       atomic.Int32
	coreChecks    atomic.Int32
	coreDenies    atomic.Bool
}

func newMountedWOPI(t *testing.T) *mountedWOPI {
	t.Helper()
	pool := testkitPool(t)
	initial, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	f := &mountedWOPI{pool: pool, actor: uploadingUser(t, pool), file: uuid.New(), initial: initial}
	f.signing.Store(initial)
	discovery := httptest.NewServer(http.HandlerFunc(f.serveDiscovery))
	t.Cleanup(discovery.Close)
	t.Setenv("WOPI_COLLABORA_URL", discovery.URL)
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_CALLBACK_URL", wopiTestCallbackURL)
	t.Setenv("WOPI_PROOF_VALIDATION", "true")
	t.Setenv("WOPI_TOKEN_SECRET", "mounted-wopi-fixture")
	port := fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	core := startCore(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/internal/authz/live-access" {
			// File's recheck of the stored tokens at start can land at any moment, and is no issuance check: it keeps
			// every token unless access is denied.
			var request domain.LiveAccessRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			level := domain.AccessUnchanged
			if f.coreDenies.Load() {
				level = domain.AccessNone
			}
			verdicts := make([]domain.LiveAccessVerdict, 0, len(request.Pairs))
			for _, pair := range request.Pairs {
				verdicts = append(verdicts, domain.LiveAccessVerdict{LiveAccessPair: pair, Level: level})
			}
			_ = json.NewEncoder(w).Encode(verdicts)
			return
		}
		f.coreChecks.Add(1)
		if r.URL.Path != "/internal/authz/file" && r.URL.Path != "/internal/authz/entity" {
			t.Errorf("unexpected Core verdict request: %s", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"allowed":%t}`, !f.coreDenies.Load())
	}))
	t.Setenv("CORE_INTERNAL_URL", "http://"+core)

	const mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	hash := sha256.Sum256(nil)
	_, err = pool.Exec(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,0,true) RETURNING content_hash)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $3,entity_bucket(platform_id()),content_hash,$4,0,'notes.docx',jsonb_build_object('format',$4::text,'format_version',1),$5,'attached'
 FROM b`, hash[:], hex.EncodeToString(hash[:]), f.file, mime, f.actor)
	require.NoError(t, err)
	// Core's re-check of an editable token asks on the document whose content the file is
	_, err = pool.Exec(t.Context(), `WITH s AS (SELECT create_space_graph(platform_id(),$1,'Office files',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2) AS id), d AS (
 INSERT INTO document(id,doc_type,role,content_file_id)
 SELECT create_entity_with_profile('document',s.id,NULL,'Office notes',NULL,NULL,$2,'office_text'),'office_text','standalone',$3 FROM s)
 SELECT 1`, "office-"+uuid.NewString(), f.actor, f.file)
	require.NoError(t, err)
	f.base = serveFileTestContainer(t, port)
	f.issuer = httpadapter.NewWOPIEditorClient("http://" + os.Getenv("FILE_INTERNAL_ADDRESS"))
	return f
}

func (f *mountedWOPI) serveDiscovery(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/hosting/discovery" {
		http.NotFound(w, r)
		return
	}
	f.fetches.Add(1)
	if f.discoveryDown.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	current := f.signing.Load()
	modulus := base64.StdEncoding.EncodeToString(current.N.Bytes())
	exponent := base64.StdEncoding.EncodeToString(big.NewInt(int64(current.E)).Bytes())
	previous := base64.StdEncoding.EncodeToString(f.initial.N.Bytes())
	_, _ = fmt.Fprintf(w, `<wopi-discovery><net-zone name="external-https"><app name="Writer">
 <action name="edit" ext="docx" urlsrc="https://collabora.test/edit"/>
 <action name="view" ext="docx" urlsrc="https://collabora.test/view"/>
 </app></net-zone><proof-key modulus="%s" exponent="%s" oldmodulus="%s" oldexponent="%s"/></wopi-discovery>`, modulus, exponent, previous, exponent)
}

func (f *mountedWOPI) issue(t *testing.T, editable bool) app.WOPIToken {
	t.Helper()
	before := f.coreChecks.Load()
	token, err := f.issuer.IssueToken(t.Context(), app.WOPITokenRequest{Actor: f.actor, File: f.file, Editable: editable})
	require.NoError(t, err)
	require.Equal(t, wopiTestCallbackURL+"/wopi/files/"+f.file.String(), token.WOPISrc)
	require.Equal(t, before+1, f.coreChecks.Load(), "private issuance uses Core's admitted mode and re-checks the stored token once")
	return token
}

func (f *mountedWOPI) checkInfo(t *testing.T, token app.WOPIToken, key *rsa.PrivateKey, suffix string) (int, string) {
	t.Helper()
	target, err := url.Parse(token.WOPISrc)
	require.NoError(t, err)
	query := target.Path + "?access_token=" + url.QueryEscape(token.AccessToken)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.base+query+suffix, nil)
	require.NoError(t, err)
	req.Host = target.Host
	req.Header.Set("X-Forwarded-Proto", target.Scheme)
	if key != nil {
		signWOPICallback(t, req, key, token.WOPISrc+"?access_token="+url.QueryEscape(token.AccessToken), token.AccessToken)
	}
	return wopiTestResponse(t, req)
}

func wopiTestResponse(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestFileContainerValidatesWOPIProofAndRefreshesRotatedKeys(t *testing.T) {
	f := newMountedWOPI(t)
	token := f.issue(t, true)
	rotated, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	status, body := f.checkInfo(t, token, f.initial, "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, "notes.docx")
	require.EqualValues(t, 1, f.fetches.Load(), "a valid forwarded callback uses primed discovery")
	status, body = f.checkInfo(t, token, nil, "")
	require.Equal(t, http.StatusUnauthorized, status, body)
	require.EqualValues(t, 1, f.fetches.Load(), "a request missing proof cannot trigger refresh")

	f.signing.Store(rotated)
	status, body = f.checkInfo(t, token, rotated, "")
	require.Equal(t, http.StatusOK, status, body)
	require.EqualValues(t, 2, f.fetches.Load(), "a rotated proof refreshes the existing discovery cache")
	status, body = f.checkInfo(t, token, f.initial, "")
	require.Equal(t, http.StatusOK, status, body)
	require.EqualValues(t, 2, f.fetches.Load(), "the prior key is admitted by the imported rollover check")
	status, body = f.checkInfo(t, token, rotated, "&extra=1")
	require.Equal(t, http.StatusUnauthorized, status, body)
}

func TestFileContainerKeepsCachedWOPIProofKeysDuringDiscoveryOutage(t *testing.T) {
	f := newMountedWOPI(t)
	token := f.issue(t, true)
	f.discoveryDown.Store(true)
	status, body := f.checkInfo(t, token, f.initial, "&different=url")
	require.Equal(t, http.StatusUnauthorized, status, body)
	require.EqualValues(t, 2, f.fetches.Load(), "the first mismatch tries discovery once")
	for range 2 {
		status, body = f.checkInfo(t, token, f.initial, "")
		require.Equal(t, http.StatusOK, status, body)
		status, body = f.checkInfo(t, token, f.initial, "&different=url")
		require.Equal(t, http.StatusUnauthorized, status, body)
	}
	require.EqualValues(t, 2, f.fetches.Load(), "valid callbacks and further mismatches do not prolong the outage")
}

func TestFileContainerIssuesWOPIModesOnThePrivateListener(t *testing.T) {
	f := newMountedWOPI(t)
	for _, want := range []struct {
		editable    bool
		action      string
		permissions string
	}{{true, "edit", "read,write"}, {false, "view", "read"}} {
		token := f.issue(t, want.editable)
		address, err := url.Parse(token.EditorURL)
		require.NoError(t, err)
		require.Equal(t, "editor.example.test", address.Host)
		require.Equal(t, "/"+want.action, address.Path)
		require.Equal(t, token.WOPISrc, address.Query().Get("WOPISrc"))
		var permissions string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT permissions FROM access_tokens WHERE token=$1 AND actor_id=$2 AND file_id=$3`,
			token.AccessToken, f.actor, f.file).Scan(&permissions))
		require.Equal(t, want.permissions, permissions)
		status, body := f.checkInfo(t, token, f.initial, "")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, fmt.Sprintf(`"UserCanWrite":%t`, want.editable))
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.base+"/wopi/token",
		strings.NewReader(fmt.Sprintf(`{"documentId":%q,"actor":%q,"editable":true}`, f.file, f.actor)))
	require.NoError(t, err)
	req.Header.Set("X-Alkemio-Actor-Id", f.actor.String())
	req.Header.Set("Content-Type", "application/json")
	f.coreDenies.Store(true)
	before := f.coreChecks.Load()
	status, body := wopiTestResponse(t, req)
	require.Equal(t, http.StatusForbidden, status, body)
	require.Equal(t, before+1, f.coreChecks.Load(), "public issuance still requires the Core verdict")
}

func signWOPICallback(t *testing.T, req *http.Request, key *rsa.PrivateKey, callback, token string) {
	t.Helper()
	ticks := time.Now().UnixNano()/100 + 621_355_968_000_000_000
	var payload bytes.Buffer
	for _, part := range []string{token, strings.ToUpper(callback)} {
		require.NoError(t, binary.Write(&payload, binary.BigEndian, uint32(len(part)))) //nolint:gosec // the fixture's short URL and token
		payload.WriteString(part)
	}
	require.NoError(t, binary.Write(&payload, binary.BigEndian, uint32(8)))
	require.NoError(t, binary.Write(&payload, binary.BigEndian, ticks))
	digest := sha256.Sum256(payload.Bytes())
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	req.Header.Set("X-WOPI-TimeStamp", strconv.FormatInt(ticks, 10))
	req.Header.Set("X-WOPI-Proof", base64.StdEncoding.EncodeToString(signature))
}
