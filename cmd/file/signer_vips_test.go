//go:build vips

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/adapter/trust"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

// devTrust is the quickstart's dev trust settings (legacy's quickstart-services.yml:56-69).
var devTrust = map[string]string{"TRUST_GATEWAY_MODE": "fixtures", "TRUST_GATEWAY_ENV": "acceptance", "TRUST_GATEWAY_CSC_API": "v1_rsa",
	"TRUST_GATEWAY_CLIENT_ID": "trust-gateway-fixtures", "TRUST_GATEWAY_CLIENT_SECRET": "fixtures",
	"TRUST_GATEWAY_REDIRECT_URI": "http://localhost:3080/oauth/cleverbase/callback",
	"TRUST_GATEWAY_RETURN_URL":   "http://localhost:3080/", "TRUST_GATEWAY_SESSION_TTL": "15m",
	"TRUST_GATEWAY_BASE_URL": "http://cleverbase-refmock:9000", "TRUST_GATEWAY_PUBLIC_BASE_URL": "http://localhost:9000",
	"TRUST_GATEWAY_TSA_URL": "http://cleverbase-refmock:9000/tsr", "TRUST_GATEWAY_AUTH_DISABLED": "true",
	// a development-only key to seal the sessions with
	"SECRETBOX_ACTIVE_VERSION": "1", "SECRETBOX_KEYS": `{"1":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)) + `"}`}

// TestATaggedFileContainerServesTheGatewayWithItsSettings is the mount witness: the public listener carries the
// provider callback, neither listener the gateway's other routes; core's client has the linked SDK check a file's own bytes;
// settings present but invalid refuse startup.
func TestATaggedFileContainerServesTheGatewayWithItsSettings(t *testing.T) {
	pool := testkitPool(t)
	for key, value := range devTrust {
		t.Setenv(key, value)
	}
	root := t.TempDir()
	public := serveFileTestContainer(t, fileContainerEnv(t, pool, root, t.TempDir()))
	internal := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	answer := func(client *http.Client, url string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil) //nolint:gosec // test listeners
		require.NoError(t, err)
		resp, err := client.Do(req) //nolint:gosec // test listeners
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}
	status, body := answer(http.DefaultClient, public+"/oauth/cleverbase/callback?state=unknown&code=x")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, "unknown_state", "the gateway answers the provider callback")
	for _, route := range []string{"/v1/sign/status?correlationId=unknown", "/v1/sign/result?correlationId=unknown", "/v1/verify"} {
		status, body = answer(h2cClient(), internal+route)
		require.Equal(t, http.StatusNotFound, status, route)
		require.NotContains(t, body, "not_found", "a missing route, not the gateway's answer")
		status, _ = answer(http.DefaultClient, public+route)
		require.Equal(t, http.StatusNotFound, status, route)
	}
	pdf, err := os.ReadFile("trust-gateway/internal/cleverbase/testdata/sample.pdf")
	require.NoError(t, err)
	target, err := storage.OpenLocal(t.Context(), root)
	require.NoError(t, err)
	unsigned := plantLegacyRepairFile(t, pool, uploadingUser(t, pool), target, "sample.pdf", "application/pdf", pdf, true)
	integrity, reasons, err := trust.New(internal).Verify(t.Context(), unsigned) // core's client
	require.NoError(t, err)
	require.False(t, integrity, "the linked SDK's VerifyPDF answers for an unsigned PDF")
	require.Contains(t, reasons, "missing_signature")
	_, _, err = trust.New(internal).Verify(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound)

	t.Setenv("TRUST_GATEWAY_RETURN_URL", "")
	t.Setenv("TRUST_GATEWAY_MODE", "live")
	err = run(context.Background(), zap.NewNop())
	require.ErrorContains(t, err, "trust gateway config", "settings present but invalid refuse startup")

	t.Setenv("TRUST_GATEWAY_RETURN_URL", devTrust["TRUST_GATEWAY_RETURN_URL"])
	t.Setenv("TRUST_GATEWAY_MODE", "fixtures")
	malformedTrustYAML(t)
	err = run(context.Background(), zap.NewNop())
	require.ErrorContains(t, err, "TRUST_GATEWAY_SESSION_TTL", "the malformed YAML value the untagged build never reads refuses this one")
}

// TestSigningJourneyAgainstTheReferenceMock is the quickstart's signing journey, with its decline, without a browser: core's
// signing services drive the gateway in two OS processes of the built cmd/file binary over one database, against legacy's reference
// mock (TRUST_REFMOCK_URL), following its immediate redirects as a browser would. Each process resumes one of the journey's two
// provider returns, a state claimed once; the session then names the one published file, whose bytes the verification
// route answers intact and its creator is served; core's final transaction makes that file the document's and deletes the preview,
// and the real gateway verifies the copy. An unfinished, a failed and a declined journey name no file, and a state is never
// claimed after its attempt's expiry.
// refmockSigner is the reference mock's RSA signer, the subject its consent presents (the mock's fixtures/pki/gen.sh: CN=Jane Doe,
// serialNumber=PNONL-123).
const refmockSigner = "PNONL-123"

func TestSigningJourneyAgainstTheReferenceMock(t *testing.T) {
	mock, binary := os.Getenv("TRUST_REFMOCK_URL"), os.Getenv("FILE_TEST_BINARY")
	require.NotEmpty(t, mock, "the reference mock: the CI vips job's service, or a local one")
	require.NotEmpty(t, binary, "the built vips cmd/file binary under test (make vips-check)")
	pool := testkitPool(t)
	ctx := t.Context()
	root := t.TempDir()
	port := fileProcessEnv(t, pool, root, t.TempDir())
	for _, address := range []string{net.JoinHostPort("127.0.0.1", port), os.Getenv("FILE_INTERNAL_ADDRESS")} {
		_, listenPort, err := net.SplitHostPort(address)
		require.NoError(t, err)
		number, err := strconv.Atoi(listenPort)
		require.NoError(t, err)
		require.Less(t, number, 32768, "the subprocess listener must be below the ephemeral range")
	}
	for key, value := range devTrust {
		t.Setenv(key, value)
	}
	t.Setenv("TRUST_GATEWAY_BASE_URL", mock)
	t.Setenv("TRUST_GATEWAY_PUBLIC_BASE_URL", mock)
	t.Setenv("TRUST_GATEWAY_TSA_URL", mock+"/tsr")
	t.Setenv("TRUST_GATEWAY_REDIRECT_URI", "http://127.0.0.1:"+port+"/oauth/cleverbase/callback")
	t.Setenv("TRUST_GATEWAY_RETURN_URL", "http://core.invalid/")
	// process starts the built cmd/file binary with the environment set so far: its own listeners, the one database.
	process := func(port string) {
		file := exec.CommandContext(ctx, binary) //nolint:gosec // the binary under test
		file.Env, file.Stdout, file.Stderr = os.Environ(), os.Stdout, os.Stderr
		require.NoError(t, file.Start())
		t.Cleanup(func() { _ = file.Process.Kill(); _ = file.Wait() })
		require.Eventually(t, func() bool { return get("http://127.0.0.1:"+port+"/live") == http.StatusOK }, 10*time.Second, 20*time.Millisecond)
	}
	process(port)
	internal := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	_, other, err := net.SplitHostPort(freeAddress(t)) // the second process, where the provider's return lands
	require.NoError(t, err)
	t.Setenv("FILE_PORT", other)
	t.Setenv("FILE_INTERNAL_ADDRESS", freeAddress(t))
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	process(other)

	signer, identity := uploadingUser(t, pool), uuid.New()
	var space, document uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Signing','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "signing-"+uuid.NewString(), signer).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Contract',NULL,NULL,$2,'pdf'),'pdf','standalone' RETURNING id`, space, signer).Scan(&document))
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	pdf, err := os.ReadFile("trust-gateway/internal/cleverbase/testdata/sample.pdf")
	require.NoError(t, err)
	content := plantLegacyRepairFile(t, pool, document, target, "contract.pdf", "application/pdf", pdf, true)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, document, content)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-memo-signing' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "signing-"+uuid.NewString(), space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`,
		signer, identity)
	require.NoError(t, err)
	linked := func(subject string) *kratos.Client { // Kratos' admin answer: the signer's linked Cleverbase subject
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"credentials": map[string]any{"oidc": map[string]any{
				"identifiers": []string{"cleverbase:" + subject}}}})
		}))
		t.Cleanup(admin.Close)
		return kratos.NewClient(admin.URL, admin.URL)
	}

	store := postgres.NewStore(pgscope.New(pool), config.CorePolicy{})
	documents := &app.DocumentService{Signing: store, Trust: trust.New(internal), Identities: linked(refmockSigner),
		Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}, Page: func(context.Context, uuid.UUID) (string, error) { return "/space/contract", nil }}
	as := app.WithActor(ctx, app.ActorContext{Requester: signer, Effective: signer})
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// get is one browser request, never following its redirect: the status, the Location ("" for none) and the body.
	get := func(address string) (int, string, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil) //nolint:gosec // the test's listeners and the mock
		require.NoError(t, err)
		resp, err := browser.Do(req) //nolint:gosec // the test's listeners and the mock
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		next := ""
		if location, err := resp.Location(); err == nil {
			next = location.String()
		}
		return resp.StatusCode, next, body
	}
	// consent follows the mock's immediate redirects to the provider's return, which names the first process; at moves it.
	consent := func(next string) string {
		t.Helper()
		for range 8 {
			if _, next, _ = get(next); strings.Contains(next, alkemio.CallbackPath+"?") {
				return next
			}
		}
		require.FailNow(t, "the mock's consent does not reach the provider's return")
		return ""
	}
	at := func(callback, process string) string {
		return strings.Replace(callback, "127.0.0.1:"+port+"/", "127.0.0.1:"+process+"/", 1)
	}

	session, err := documents.RequestSignature(as, document)
	require.NoError(t, err)
	// journey is the row's journey: the gateway's status and reason, its sealed handle, and the published file.
	journey := func(id uuid.UUID) (status, reason string, handle []byte, result *uuid.UUID) {
		t.Helper()
		var encoded string
		require.NoError(t, pool.QueryRow(ctx, `SELECT session->'gateway'->>'Status',COALESCE(session->'gateway'->>'Reason',''),
 COALESCE(session->'gateway'->>'Handle',''),(session->>'resultFileId')::uuid FROM attestation WHERE id=$1`, id).Scan(&status, &reason, &encoded, &result))
		handle, err := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, err)
		return status, reason, handle, result
	}
	state, _, handle, result := journey(session.Attestation.ID)
	require.Equal(t, []any{"authorizing", (*uuid.UUID)(nil)}, []any{state, result}, "an unfinished journey names no file")
	require.NotEmpty(t, handle)
	require.EqualValues(t, 1, handle[0], "the key version first")
	require.NotContains(t, string(handle), "%PDF", "the handle is sealed at rest")
	service := consent(session.RedirectURL)
	_, next, _ := get(at(service, other)) // the second process resumes the service authorization, the first the credential's
	_, next, _ = get(at(consent(next), port))
	back, err := url.Parse(next)
	require.NoError(t, err)
	require.Equal(t, "http://core.invalid/space/contract?signingAttemptId="+session.Attestation.ID.String(), back.String(),
		"the journey completes and the return lands on the document's page")
	code, _, body := get(at(service, port))
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, string(body), "unknown_state", "the provider's state is consumed once across the two processes")
	attempt := session.Attestation.ID
	state, _, _, result = journey(attempt)
	require.Equal(t, "completed", state)
	require.NotNil(t, result, "a completed journey names its published file")
	var published int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE name='signed.pdf'`).Scan(&published))
	require.Equal(t, 1, published)
	intact, reasons, err := trust.New(internal).Verify(ctx, *result)
	require.NoError(t, err)
	require.True(t, intact, reasons)
	access := &app.FileAccessService{Repository: store}
	for actor, reads := range map[uuid.UUID]bool{signer: true, uploadingUser(t, pool): false} {
		allowed, err := access.Check(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}), actor, *result, app.FileAccessRequest{})
		require.NoError(t, err)
		require.Equal(t, reads, allowed.Allowed, "the published file opens to its creator only while the attempt is pending")
	}
	code, _, signed := download(t, "http://127.0.0.1:"+port+"/api/files/"+result.String(), map[string]string{middleware.ForwardedActorIDHeader: signer.String()})
	require.Equal(t, http.StatusOK, code)
	completed, err := documents.CompleteSignature(as, attempt)
	require.NoError(t, err)
	require.Equal(t, "valid", completed.Status)
	var status string
	var owner, payload *uuid.UUID
	var hash, cleared []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT a.status,a.session,f.id,f.owner_entity_id,f.content_hash FROM attestation a
 JOIN file f ON f.id=a.payload_file_id WHERE a.id=$1`, attempt).Scan(&status, &cleared, &payload, &owner, &hash))
	sum := sha256.Sum256(signed)
	require.Equal(t, []any{"valid", []byte(nil), *result, document, sum[:]}, []any{status, cleared, *payload, *owner, hash},
		"the session is cleared and the published file is the document's")
	var previews int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE id=$1`, session.Preview.ID).Scan(&previews))
	require.Zero(t, previews, "the preview is deleted in the final transaction")
	verified, err := documents.VerifyAttestation(as, attempt)
	require.NoError(t, err)
	require.JSONEq(t, `{"status":"VERIFIED"}`, string(verified.Verification), "the real gateway verifies the mock-signed copy")
	changed := bytes.Clone(signed)
	changed[bytes.Index(changed, []byte("obj"))-2] ^= 1 // the first object's generation number, inside the signed range
	intact, reasons, err = trust.New(internal).Verify(ctx, plantLegacyRepairFile(t, pool, document, target, "changed.pdf", "application/pdf", changed, true))
	require.NoError(t, err)
	require.False(t, intact, "a changed copy")
	require.NotEmpty(t, reasons)

	// end ends a journey that came back, by core's mutation: the gateway's status and reason, then the attempt's end, its attached file and
	// whether its preview remains.
	end := func(attempt app.SignatureSession, returned string) ([]any, []any) {
		t.Helper()
		back, err := url.Parse(returned)
		require.NoError(t, err)
		require.Equal(t, attempt.Attestation.ID.String(), back.Query().Get("signingAttemptId"))
		state, reason, _, result := journey(attempt.Attestation.ID)
		require.Nil(t, result, "no result")
		completed, err := documents.CompleteSignature(as, attempt.Attestation.ID)
		require.NoError(t, err)
		require.Equal(t, attempt.Attestation.ID, completed.ID)
		var status string
		var payload *uuid.UUID
		var previews int
		var session []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT status,payload_file_id,(SELECT count(*) FROM file WHERE id=$2),session FROM attestation
 WHERE id=$1`, attempt.Attestation.ID, attempt.Preview.ID).Scan(&status, &payload, &previews, &session))
		require.Empty(t, session, "an ended attempt keeps no session")
		return []any{state, reason}, []any{status, payload, previews}
	}
	// A journey bound to another Cleverbase subject than the signer the mock presents fails at its consent.
	mismatched := *documents
	mismatched.Identities = linked("PNONL-999")
	failing, err := mismatched.RequestSignature(as, document)
	require.NoError(t, err)
	for next = failing.RedirectURL; !strings.HasPrefix(next, "http://core.invalid/"); {
		_, next, _ = get(consent(next))
	}
	gateway, ended := end(failing, next)
	require.Equal(t, []any{"failed", "identity_mismatch"}, gateway, "the SDK refuses the signer the mock presents")
	require.Equal(t, []any{"failed", (*uuid.UUID)(nil), 0}, ended, "a failed journey attaches nothing, its preview deleted")
	// A decline: the mock's authorization always grants, so the test stands in for the provider's redirect and delivers the return
	// a real decline brings (error=access_denied with the journey's state) to the real gateway.
	declining, err := documents.RequestSignature(as, document)
	require.NoError(t, err)
	declined, err := url.Parse(consent(declining.RedirectURL))
	require.NoError(t, err)
	query := declined.Query()
	query.Del("code")
	query.Set("error", "access_denied")
	declined.RawQuery = query.Encode()
	_, next, _ = get(declined.String())
	gateway, ended = end(declining, next)
	require.Equal(t, []any{"declined", "declined"}, gateway)
	require.Equal(t, []any{"cancelled", (*uuid.UUID)(nil), 0}, ended, "a declined journey attaches nothing, its preview deleted")

	expiring, err := documents.RequestSignature(as, document)
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT session FROM attestation WHERE id=$1`, expiring.Attestation.ID).Scan(&raw))
	var stored map[string]any
	require.NoError(t, json.Unmarshal(raw, &stored))
	past := time.Now().Add(-time.Minute) // the store's value, its journey's deadline moved into the past
	stored["deadline"], stored["gateway"].(map[string]any)["ExpiresAt"] = past, past
	raw, err = json.Marshal(stored)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE attestation SET session=$2 WHERE id=$1`, expiring.Attestation.ID, raw)
	require.NoError(t, err)
	code, _, body = get(consent(expiring.RedirectURL))
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, string(body), "unknown_state", "a state is never claimed after its attempt expired")
	overdue, err := documents.CompleteSignature(as, expiring.Attestation.ID)
	require.NoError(t, err)
	require.Equal(t, "expired", overdue.Status, "past its deadline an attempt ends expired")
}
