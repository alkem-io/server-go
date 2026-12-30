package kratos_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestIdentityReadsLegacyOIDCTraits(t *testing.T) {
	for _, tt := range []struct {
		json string
		want *bool
	}{
		{`" YeS "`, new(true)},
		{`"0"`, new(false)},
		{`false`, new(false)},
		{`1`, nil},
		{`null`, nil},
	} {
		t.Run(tt.json, func(t *testing.T) {
			id := uuid.New()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"id":%q,"traits":{"display_name":"Ada","accepted_terms":%s}}`, id, tt.json)
			}))
			defer server.Close()
			observed, err := kratos.NewClient(server.URL, server.URL).Identity(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, "Ada", observed.DisplayName)
			require.Equal(t, tt.want, observed.Terms)
		})
	}
}

func TestIdentityReadsRedactedCredentialMetadata(t *testing.T) {
	id := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/admin/identities/"+id.String(), r.URL.Path)
		require.Equal(t, []string{"webauthn"}, r.URL.Query()["include_credential"], "WebAuthn key metadata only")
		require.Len(t, r.URL.Query(), 1)
		_, err := fmt.Fprintf(w, `{"id":%q,"state":"active","updated_at":"2026-10-22T10:00:00Z",
			"traits":{"email":"person@example.test","accepted_terms":true,"name":{"first":"First","last":"Last"}},
			"verifiable_addresses":[{"value":"other@example.test","verified":true},{"value":"PERSON@example.test","verified":false}],
			"credentials":{"password":{"updated_at":"2026-10-22T09:00:00Z"},"webauthn":{"config":{"credentials":[{"is_passwordless":false,"added_at":"2026-10-22T08:00:00Z"},{"is_passwordless":true,"added_at":"2026-10-22T08:30:00Z"}]}},"totp":{"created_at":"2026-10-22T07:00:00.5Z"},
			"oidc":{"identifiers":["linkedin:one","github:one","github:two","partner-SSO:one","partner-SSO:two","cleverbase:one","microsoft:one","apple:one","apple:two","apple-other:one","github-other:one","unknown:one","broken","broken:"]}}}`, id)
		require.NoError(t, err)
	}))
	defer server.Close()
	observed, err := kratos.NewClient(server.URL, server.URL, "partner-SSO", "linkedin", "github", "broken").Identity(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, id, observed.ID)
	require.Equal(t, "person@example.test", observed.Email)
	require.Equal(t, "First", observed.FirstName)
	require.Equal(t, "Last", observed.LastName)
	require.Equal(t, "active", observed.State)
	require.Equal(t, new(true), observed.Terms)
	require.False(t, observed.EmailVerified)
	require.Equal(t, time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC), *observed.PasswordCredentialUpdatedAt)
	require.Equal(t, time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC), observed.UpdatedAt)
	require.Equal(t, []string{"oidc", "password", "totp", "webauthn"}, observed.CredentialTypes, "second factors are configured methods too (#395)")
	require.Equal(t, []string{"github", "linkedin", "partner-SSO"}, observed.OIDCProviders)
}

func TestIdentityListsWebAuthnOnlyForAnEnrolledSecondFactorKey(t *testing.T) {
	for _, test := range []struct {
		name, webauthn string
		want           []string
	}{
		// The identity schema's e-mail identifier leaves a key-less WebAuthn credential on every identity (#395).
		{"identifier only", `{"identifiers":["person@example.test"],"config":{"credentials":[]}}`, []string{"passkey", "lookup_secret"}},
		{"passwordless key", `{"config":{"credentials":[{"is_passwordless":true}]}}`, []string{"passkey", "lookup_secret"}},
		{"second-factor key", `{"config":{"credentials":[{"is_passwordless":true},{"is_passwordless":false}]}}`, []string{"passkey", "webauthn", "lookup_secret"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := uuid.New()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, err := fmt.Fprintf(w, `{"id":%q,"credentials":{"webauthn":%s,"passkey":{},"lookup_secret":{}}}`, id, test.webauthn)
				require.NoError(t, err)
			}))
			defer server.Close()
			observed, err := kratos.NewClient(server.URL, server.URL).Identity(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, test.want, observed.CredentialTypes, "a passkey or the identifier entry is not a second-factor key")
		})
	}
}

func TestKratosAdminErrorsFailClosedAndDeleteAbsentIsDone(t *testing.T) {
	id := uuid.New()
	for _, test := range []struct {
		name     string
		status   int
		body     string
		expected error
	}{
		{"missing", 404, `{}`, domain.ErrNotFound},
		{"invalid", 400, `{}`, domain.ErrInvalid},
		{"unprocessable", 422, `{}`, domain.ErrInvalid},
		{"conflict", 409, `{}`, domain.ErrConflict},
		{"unavailable", 503, `{}`, nil},
		{"malformed", 200, `{`, nil},
		{"wrong-identity", 200, fmt.Sprintf(`{"id":%q}`, uuid.New()), domain.ErrInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, err := w.Write([]byte(test.body))
				require.NoError(t, err)
			}))
			defer server.Close()
			client := kratos.NewClient(server.URL, server.URL)
			_, err := client.Identity(context.Background(), id)
			require.Error(t, err)
			if test.expected != nil {
				require.ErrorIs(t, err, test.expected)
			}
			if test.status == 404 {
				require.NoError(t, client.DeleteIdentity(context.Background(), id))
			}
		})
	}
	invalid := kratos.NewClient("://bad", "://bad")
	_, err := invalid.Identity(context.Background(), id)
	require.ErrorContains(t, err, "request")
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client := kratos.NewClient(server.URL, server.URL)
	server.Close()
	require.Error(t, client.DeleteIdentity(context.Background(), id))
	_, err = client.Identities(context.Background(), "")
	require.Error(t, err)
}

func TestIdentityPaginationUsesOnlyOpaqueTokenOnConfiguredAuthority(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, "/admin/identities", r.URL.Path)
		if calls == 1 {
			require.Empty(t, r.URL.Query())
			w.Header().Set("Link", `<https://other-instance.invalid/admin/identities?page_token=opaque%2B%2F>; rel="next"`)
			_, err := fmt.Fprintf(w, `[{"id":%q}]`, first)
			require.NoError(t, err)
		} else {
			require.Equal(t, "opaque+/", r.URL.Query().Get("page_token"))
			_, err := fmt.Fprintf(w, `[{"id":%q}]`, second)
			require.NoError(t, err)
		}
	}))
	defer server.Close()
	client := kratos.NewClient(server.URL, server.URL)
	page, err := client.Identities(context.Background(), "")
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{first}, page.IDs)
	require.Equal(t, "opaque+/", page.Next)
	page, err = client.Identities(context.Background(), page.Next)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{second}, page.IDs)
	require.Empty(t, page.Next)
	require.Equal(t, 2, calls)
}

func TestIdentityPaginationRejectsMalformedProviderPages(t *testing.T) {
	for _, test := range []struct{ name, body, link string }{
		{"invalid-json", `{`, ""},
		{"invalid-id", `[{"id":"invalid"}]`, ""},
		{"missing-id", `[{}]`, ""},
		{"missing-token", `[]`, `<https://kratos.invalid/admin/identities>; rel="next"`},
		{"invalid-link", `[]`, `not-a-link; rel="next"`},
		{"invalid-url", `[]`, `<http://[invalid>; rel="next"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Link", test.link)
				_, err := w.Write([]byte(test.body))
				require.NoError(t, err)
			}))
			defer server.Close()
			_, err := kratos.NewClient(server.URL, server.URL).Identities(context.Background(), "")
			require.Error(t, err)
		})
	}
}

func TestSecondFactorWaysReadsOnlyKeyMetadataAndKeepsCountBounded(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	for _, tc := range []struct {
		name, credentials string
		want              int
	}{
		{"passkey only", `{"passkey":{}}`, 0},
		{"every counted method", `{"totp":{},"lookup_secret":{},"passkey":{},"webauthn":{"config":{"credentials":[{"is_passwordless":true},{"is_passwordless":false},{}]}}}`, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/admin/identities/"+id.String(), r.URL.Path)
				assert.Equal(t, []string{"webauthn"}, r.URL.Query()["include_credential"])
				_, err := fmt.Fprintf(w, `{"id":%q,"credentials":%s}`, id, tc.credentials)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			count, err := kratos.NewClient(server.URL, server.URL).SecondFactorWays(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, tc.want, count)
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := kratos.NewClient(server.URL, server.URL).SecondFactorWays(ctx, id)
	require.ErrorIs(t, err, context.DeadlineExceeded, "the caller's deadline ends a hung read")
}

// Kratos answers are read whole and waited for under the caller's context only: a page of 250 identities above the
// 1 MiB once read, a native login reply above it, and answers slower than the 10 s client and 5 s request deadlines
// once applied all succeed.
func TestKratosAnswersAboveTheRemovedCapsSucceed(t *testing.T) {
	t.Parallel()
	t.Run("a 250-identity page above 1 MiB", func(t *testing.T) {
		t.Parallel()
		ids := make([]uuid.UUID, 250)
		rows := make([]map[string]any, len(ids))
		for i := range ids {
			ids[i] = uuid.New()
			rows[i] = map[string]any{"id": ids[i], "traits": map[string]any{"email": fmt.Sprintf("%d@example.test", i),
				"name": map[string]string{"first": strings.Repeat("n", 5000)}}}
		}
		page, err := json.Marshal(rows)
		require.NoError(t, err)
		require.Greater(t, len(page), 1<<20)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(page) }))
		t.Cleanup(server.Close)
		client := kratos.NewClient(server.URL, server.URL)
		listed, _, err := client.ListIdentities(t.Context(), "", 250)
		require.NoError(t, err)
		require.Len(t, listed, 250)
		require.Equal(t, ids[249], listed[249].ID)
		captured, err := client.Identities(t.Context(), "")
		require.NoError(t, err)
		require.Equal(t, ids, captured.IDs)
	})
	t.Run("a native login reply above 1 MiB", func(t *testing.T) {
		t.Parallel()
		flow, actor, padding := uuid.New(), uuid.New(), strings.Repeat("p", 1<<20)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprintf(w, `{"id":%q,"ui":%q}`, flow, padding)
				return
			}
			_, _ = fmt.Fprintf(w, `{"session":{"identity":{"id":%q}},"ui":%q}`, actor, padding)
		}))
		t.Cleanup(server.Close)
		got, status, err := kratos.NewClient(server.URL, server.URL).NativePasswordLogin(t.Context(), "a@example.test", "secret")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, actor, got)
	})
	// Each answer comes after both the 10 s client deadline and the 5 s request deadline that once ended it.
	slow := func(t *testing.T, body string) *kratos.Client {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(10*time.Second + 500*time.Millisecond):
				_, _ = io.WriteString(w, body)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(server.Close)
		return kratos.NewClient(server.URL, server.URL)
	}
	id := uuid.New()
	t.Run("a slow second-factor count", func(t *testing.T) {
		t.Parallel()
		count, err := slow(t, fmt.Sprintf(`{"id":%q,"credentials":{"totp":{}}}`, id)).SecondFactorWays(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, 1, count)
	})
	t.Run("a slow second-factor reset read", func(t *testing.T) {
		t.Parallel()
		removed, err := slow(t, fmt.Sprintf(`{"id":%q,"credentials":{}}`, id)).RemoveSecondFactors(t.Context(), id)
		require.NoError(t, err)
		require.Empty(t, removed)
	})
}

// certificate is a synthetic signing certificate whose subject carries serial, if any.
func certificate(t *testing.T, serial string) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "Synthetic signer", SerialNumber: serial},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func idToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

// TestCleverbaseSubjectReadsLegacysSignerIdentity is legacy getCleverbaseSubject's cases
// (kratos.service.ts:515-573, kratos.service.spec.ts:567-700) over a Kratos admin identity read with include_credential=oidc.
func TestCleverbaseSubjectReadsLegacysSignerIdentity(t *testing.T) {
	const claim = "com.cleverbase.signing_certificate"
	identity := map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "oidc", r.URL.Query().Get("include_credential"))
		require.NoError(t, json.NewEncoder(w).Encode(identity))
	}))
	t.Cleanup(server.Close)
	client := kratos.NewClient(server.URL, server.URL)
	stored := func(identifiers []string, token any) map[string]any {
		provider := map[string]any{"provider": "cleverbase"}
		if token != nil {
			provider["initial_id_token"] = token
		}
		return map[string]any{"credentials": map[string]any{"oidc": map[string]any{"identifiers": identifiers,
			"config": map[string]any{"providers": []any{map[string]any{"provider": "linkedin", "initial_id_token": "x"}, provider}}}}}
	}
	subject := []string{"linkedin:other", "cleverbase:subject-from-provider"}
	for name, tc := range map[string]struct {
		identity map[string]any
		want     string
	}{
		"the certificate's subject serialNumber": {stored(subject, idToken(t, map[string]any{claim: certificate(t, "PNONL-123")})), "PNONL-123"},
		"no initial id_token":                    {stored(subject, nil), "subject-from-provider"},
		"a blank token":                          {stored(subject, "  "), "subject-from-provider"},
		"a token without the claim":              {stored(subject, idToken(t, map[string]any{"sub": "x"})), "subject-from-provider"},
		"an unreadable token":                    {stored(subject, "not-a-jwt"), ""},
		"a claim that is no string":              {stored(subject, idToken(t, map[string]any{claim: 123})), ""},
		"a claim that is no certificate":         {stored(subject, idToken(t, map[string]any{claim: "not-a-certificate"})), ""},
		"a certificate without serialNumber":     {stored(subject, idToken(t, map[string]any{claim: certificate(t, "")})), ""},
		"no cleverbase identifier":               {stored([]string{"linkedin:other"}, nil), ""},
		"an empty cleverbase identifier":         {stored([]string{"cleverbase:"}, nil), ""},
	} {
		identity = tc.identity
		got, err := client.CleverbaseSubject(t.Context(), uuid.New())
		require.NoError(t, err, name)
		require.Equal(t, tc.want, got, name)
	}
	identity = nil
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	_, err := client.CleverbaseSubject(t.Context(), uuid.New())
	require.Error(t, err)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) })
	_, err = client.CleverbaseSubject(t.Context(), uuid.New())
	require.Error(t, err)
}
