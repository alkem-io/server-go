package kratos_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestKratosSupportResetOnNativeProvider(t *testing.T) {
	f := testkit.KratosCapture(t)
	ctx := t.Context()
	httpClient := &http.Client{Timeout: 10 * time.Second}
	const email = "reset-fixture@example.test"
	const oldPassword = "synthetic reset fixture password"
	call := func(method, url, body string, status int, out any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		require.Equal(t, status, resp.StatusCode)
		if out != nil {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
		require.NoError(t, resp.Body.Close())
	}
	var member struct{ ID uuid.UUID }
	const retained = `"schema_id":"default","state":"active","traits":{"email":"reset-fixture@example.test","accepted_terms":true,"name":{"first":"Reset","last":"Fixture"}},"metadata_public":{"label":"public fixture"},"metadata_admin":{"label":"private fixture"},"external_id":"reset-fixture"`
	call(http.MethodPost, f.AdminURL+"/admin/identities", fmt.Sprintf(`{%s,"credentials":{"password":{"config":{"password":%q}}}}`, retained, oldPassword), http.StatusCreated, &member)
	require.NotEqual(t, uuid.Nil, member.ID)
	provider := kratos.NewClient(f.AdminURL, f.PublicURL)
	login := func(status int) {
		t.Helper()
		var flow struct{ ID uuid.UUID }
		call(http.MethodGet, f.PublicURL+"/self-service/login/api", "", http.StatusOK, &flow)
		body := fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, oldPassword)
		call(http.MethodPost, f.PublicURL+"/self-service/login?flow="+flow.ID.String(), body, status, nil)
	}
	login(http.StatusOK)

	// The one PATCH removes second-factor WebAuthn keys and preserves passwordless ones.
	tag, err := f.Owner.Exec(ctx, `UPDATE identity_credentials c
 SET config='{"credentials":[{"is_passwordless":true},{"is_passwordless":false}]}'::jsonb
 FROM identity_credential_types t
 WHERE c.identity_credential_type_id=t.id AND c.identity_id=$1 AND t.name='webauthn'`, member.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	tag, err = f.Owner.Exec(ctx, `INSERT INTO identity_credentials(id,identity_id,identity_credential_type_id,config,created_at,updated_at,nid)
 SELECT uuidv7(), i.id, t.id, '{}'::jsonb, now(), now(), i.nid
 FROM identities i CROSS JOIN identity_credential_types t
 WHERE i.id=$1 AND t.name IN ('totp','lookup_secret','passkey','oidc')`, member.ID)
	require.NoError(t, err)
	require.EqualValues(t, 4, tag.RowsAffected())
	read := func() map[string]json.RawMessage {
		t.Helper()
		var value map[string]json.RawMessage
		call(http.MethodGet, f.AdminURL+"/admin/identities/"+member.ID.String(), "", http.StatusOK, &value)
		return value
	}
	before := read()
	var mark int64
	require.NoError(t, f.Owner.QueryRow(ctx, `SELECT COALESCE(max(id),0) FROM kratos_outbox`).Scan(&mark))
	removed, err := provider.RemoveSecondFactors(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, []identity.SecondFactorCredential{identity.SecondFactorTOTP, identity.SecondFactorWebAuthn, identity.SecondFactorRecovery}, removed)
	var transactions int // the capture stamps each hint with its transaction's start
	require.NoError(t, f.Owner.QueryRow(ctx, `SELECT count(DISTINCT changed_at) FROM kratos_outbox WHERE identity_id=$1 AND id>$2`,
		member.ID, mark).Scan(&transactions))
	require.Equal(t, 1, transactions, "the reset is one Kratos transaction, so the capture tells the person once")
	removed, err = provider.RemoveSecondFactors(ctx, member.ID)
	require.NoError(t, err)
	require.Empty(t, removed, "a passkey is left, and nothing else to remove")
	replaced, changedAt, err := provider.ReplaceResetPassword(ctx, member.ID)
	require.NoError(t, err)
	require.True(t, replaced)
	require.NotNil(t, changedAt)
	require.WithinDuration(t, time.Now(), *changedAt, time.Minute)
	after := read()
	for _, key := range []string{"schema_id", "state", "traits", "metadata_public", "metadata_admin", "external_id"} {
		require.JSONEq(t, string(before[key]), string(after[key]), key)
	}
	for _, key := range []string{"recovery_addresses", "verifiable_addresses"} {
		require.NotEmpty(t, after[key])
		require.True(t, !bytes.Equal(after[key], []byte("null")), key)
	}
	rows, err := f.Owner.Query(ctx, `SELECT t.name FROM identity_credentials c JOIN identity_credential_types t
 ON t.id=c.identity_credential_type_id WHERE c.identity_id=$1 ORDER BY t.name`, member.ID)
	require.NoError(t, err)
	var kinds []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		kinds = append(kinds, name)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"oidc", "passkey", "password", "webauthn"}, kinds)
	var webauthn []byte
	require.NoError(t, f.Owner.QueryRow(ctx, `SELECT c.config FROM identity_credentials c JOIN identity_credential_types t
 ON t.id=c.identity_credential_type_id WHERE c.identity_id=$1 AND t.name='webauthn'`, member.ID).Scan(&webauthn))
	var saved struct {
		Credentials []struct {
			Passwordless bool `json:"is_passwordless"`
		}
	}
	require.NoError(t, json.Unmarshal(webauthn, &saved))
	require.Len(t, saved.Credentials, 1)
	require.True(t, saved.Credentials[0].Passwordless)
	login(http.StatusBadRequest)
	_, err = f.Owner.Exec(ctx, `DELETE FROM identity_credentials c USING identity_credential_types t
 WHERE c.identity_id=$1 AND c.identity_credential_type_id=t.id AND t.name='password'`, member.ID)
	require.NoError(t, err)
	for _, id := range []uuid.UUID{member.ID, uuid.New()} {
		replaced, changedAt, err := provider.ReplaceResetPassword(ctx, id)
		require.NoError(t, err)
		require.False(t, replaced)
		require.Nil(t, changedAt)
	}
}

func TestKratosSupportResetUsesFiveSecondRequestDeadline(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(7 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	ctx := t.Context()
	client := kratos.NewClient(server.URL, server.URL)
	begin := time.Now()
	removed, err := client.RemoveSecondFactors(ctx, uuid.New())
	require.ErrorContains(t, err, "context deadline exceeded")
	require.Empty(t, removed)
	require.InDelta(t, 5, time.Since(begin).Seconds(), 0.9)
}

// The reset's one PATCH removes what Kratos's own credential delete removes: the WebAuthn credential as a whole when no
// passkey is left (the key-less identifier entry included), else only its other keys, from the end.
func TestKratosSupportResetPatchesWhatTheCredentialDeleteRemoves(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, credentials, patch string
		removed                  []identity.SecondFactorCredential
	}{
		{"every factor, a passkey kept", `"totp":{},"lookup_secret":{},"webauthn":{"config":{"credentials":[{"is_passwordless":false},{"is_passwordless":true},{"is_passwordless":false}]}}`,
			`[{"op":"remove","path":"/credentials/totp"},{"op":"remove","path":"/credentials/webauthn/config/credentials/2"},{"op":"remove","path":"/credentials/webauthn/config/credentials/0"},{"op":"remove","path":"/credentials/lookup_secret"}]`,
			[]identity.SecondFactorCredential{identity.SecondFactorTOTP, identity.SecondFactorWebAuthn, identity.SecondFactorRecovery}},
		{"no passkey left", `"webauthn":{"config":{"credentials":[{"is_passwordless":false}]}}`,
			`[{"op":"remove","path":"/credentials/webauthn"}]`, []identity.SecondFactorCredential{identity.SecondFactorWebAuthn}},
		{"identifier entry only", `"webauthn":{"identifiers":["person@example.test"],"config":{"credentials":[]}}`,
			`[{"op":"remove","path":"/credentials/webauthn"}]`, []identity.SecondFactorCredential{identity.SecondFactorWebAuthn}},
		{"passkeys only", `"webauthn":{"config":{"credentials":[{"is_passwordless":true}]}},"passkey":{}`, "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := uuid.New()
			var patched string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					raw, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					patched = string(raw)
					return
				}
				require.Equal(t, "webauthn", r.URL.Query().Get("include_credential"))
				_, err := fmt.Fprintf(w, `{"id":%q,"credentials":{%s}}`, id, test.credentials)
				require.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			removed, err := kratos.NewClient(server.URL, server.URL).RemoveSecondFactors(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, test.removed, removed)
			if test.patch == "" {
				require.Empty(t, patched, "nothing to remove writes nothing")
				return
			}
			require.JSONEq(t, test.patch, patched)
		})
	}
}

func TestKratosSupportResetReportsProviderFailureAndConfirmedPasswordWrite(t *testing.T) {
	id := uuid.New()
	present := fmt.Sprintf(`{"id":%q,"credentials":{"password":{"updated_at":"2026-01-02T03:04:05Z"}}}`, id)
	for _, test := range []struct {
		name, initial    string
		get, put, reread int
		confirmed        bool
	}{
		{name: "read unavailable", get: 503},
		{name: "malformed", get: 200, initial: `{`},
		{name: "identity mismatch", get: 200, initial: fmt.Sprintf(`{"id":%q}`, uuid.New())},
		{name: "write refused", get: 200, initial: present, put: 503},
		{name: "confirmation read fails after write", get: 200, initial: present, put: 200, reread: 503, confirmed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var wrote atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					wrote.Store(true)
					w.WriteHeader(test.put)
					return
				}
				require.Equal(t, "password", r.URL.Query().Get("include_credential"))
				status := test.get
				if wrote.Load() {
					status = test.reread
				}
				w.WriteHeader(status)
				_, err := w.Write([]byte(test.initial))
				require.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			client := kratos.NewClient(server.URL, server.URL)
			changed, timestamp, err := client.ReplaceResetPassword(t.Context(), id)
			require.Error(t, err)
			require.Equal(t, test.confirmed, changed)
			require.Nil(t, timestamp)
		})
	}
}

func TestResetSessionsUsesTheFilteredProviderTotal(t *testing.T) {
	for _, tc := range []struct {
		name, total              string
		listStatus, deleteStatus int
		revoked                  int
	}{
		{name: "total exceeds the first page", total: "2", listStatus: http.StatusOK, deleteStatus: http.StatusNoContent, revoked: 2},
		{name: "empty", total: "0", listStatus: http.StatusOK, deleteStatus: http.StatusNoContent},
		{name: "missing total", listStatus: http.StatusOK},
		{name: "total exceeds GraphQL Int", total: "2147483648", listStatus: http.StatusOK},
		{name: "listing fails", listStatus: http.StatusServiceUnavailable},
		{name: "invalidate fails", total: "2", listStatus: http.StatusOK, deleteStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/admin/identities/"+id.String()+"/sessions", r.URL.Path)
				switch calls.Add(1) {
				case 1:
					require.Equal(t, http.MethodGet, r.Method)
					require.Equal(t, "true", r.URL.Query().Get("active"))
					require.Equal(t, "1", r.URL.Query().Get("page_size"))
					w.Header().Set("X-Total-Count", tc.total)
					w.WriteHeader(tc.listStatus)
					body := "[]"
					if tc.total == "2" {
						body = `[{"id":"` + id.String() + `"}]`
					}
					_, _ = w.Write([]byte(body))
				case 2:
					require.Equal(t, http.MethodDelete, r.Method)
					require.NotZero(t, tc.deleteStatus)
					w.WriteHeader(tc.deleteStatus)
				default:
					t.Error("unexpected session request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)

			count, err := kratos.NewClient(server.URL, server.URL).RevokeResetSessions(t.Context(), id)
			require.Equal(t, tc.revoked, count)
			if tc.deleteStatus == 0 {
				require.EqualValues(t, 1, calls.Load())
			} else {
				require.EqualValues(t, 2, calls.Load())
			}
			switch {
			case tc.listStatus == http.StatusServiceUnavailable || tc.deleteStatus == http.StatusServiceUnavailable:
				var status interface{ HTTPStatus() int }
				require.ErrorAs(t, err, &status)
				require.Equal(t, http.StatusServiceUnavailable, status.HTTPStatus())
			case tc.deleteStatus == 0:
				require.ErrorIs(t, err, domain.ErrUnavailable)
			default:
				require.NoError(t, err)
			}
		})
	}
}
