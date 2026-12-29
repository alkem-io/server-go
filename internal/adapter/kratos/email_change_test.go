package kratos_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

// The address and its verification are one provider write, so the new address is never seen unverified in between; a
// provider that reports the new address unverified fails the change instead of leaving it to a later verification.
func TestChangeEmailWritesTheAddressAndItsVerificationOnce(t *testing.T) {
	for _, verification := range []string{"verified", "unverified", "absent address"} {
		t.Run(verification, func(t *testing.T) {
			id := uuid.New()
			stamp := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/admin/identities/"+id.String(), r.URL.Path)
				if r.Method == http.MethodGet {
					require.Equal(t, "include_credential=webauthn", r.URL.RawQuery)
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": id, "traits": map[string]string{"email": "old@example.test"}}))
					return
				}
				require.Equal(t, http.MethodPatch, r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var operations []map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&operations))
				patches++
				require.Len(t, operations, 2)
				require.Equal(t, map[string]any{"op": "replace", "path": "/traits/email", "value": "new@example.test"}, operations[0])
				require.Equal(t, "replace", operations[1]["op"])
				require.Equal(t, "/verifiable_addresses", operations[1]["path"])
				addresses := operations[1]["value"].([]any)
				require.Len(t, addresses, 1)
				address := addresses[0].(map[string]any)
				require.Equal(t, "new@example.test", address["value"])
				require.Equal(t, true, address["verified"])
				require.Equal(t, "completed", address["status"])
				_, err := time.Parse(time.RFC3339Nano, address["verified_at"].(string))
				require.NoError(t, err)
				response := map[string]any{"id": id, "state": "active", "updated_at": stamp,
					"traits": map[string]any{"email": "new@example.test", "accepted_terms": true, "name": map[string]string{"first": "Ann", "last": "Lee"}}}
				response["credentials"] = map[string]any{"oidc": map[string]any{"identifiers": []string{"apple:old", "partner-SSO:one"}}}
				switch verification {
				case "verified":
					response["verifiable_addresses"] = []map[string]any{{"value": "NEW@example.test", "verified": true}}
				case "unverified":
					response["verifiable_addresses"] = []map[string]any{{"value": "NEW@example.test", "verified": false}}
				}
				require.NoError(t, json.NewEncoder(w).Encode(response))
			}))
			t.Cleanup(server.Close)
			updated, err := kratos.NewClient(server.URL, server.URL, "partner-SSO").ChangeEmail(context.Background(), id, "old@example.test", "new@example.test")
			require.Equal(t, 1, patches)
			if verification != "verified" {
				require.ErrorIs(t, err, domain.ErrConflict)
				require.Nil(t, updated)
				return
			}
			require.NoError(t, err)
			require.Equal(t, id, updated.ID)
			require.Equal(t, "new@example.test", updated.Email)
			require.True(t, updated.EmailVerified)
			require.Equal(t, "Ann", updated.FirstName)
			require.Equal(t, []string{"partner-SSO"}, updated.OIDCProviders)
			require.Equal(t, new(true), updated.Terms)
			require.Equal(t, stamp, updated.UpdatedAt)
		})
	}
}

func TestChangeEmailRejectsStaleOrUnconfirmedProviderValues(t *testing.T) {
	for _, scenario := range []string{"stale", "read unavailable", "patch unavailable", "conflict", "malformed", "wrong identity", "wrong email"} {
		t.Run(scenario, func(t *testing.T) {
			id := uuid.New()
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if scenario == "read unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					email := "old@example.test"
					if scenario == "stale" {
						email = "other@example.test"
					}
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": id, "traits": map[string]string{"email": email}}))
					return
				}
				patches++
				switch scenario {
				case "patch unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "conflict":
					w.WriteHeader(http.StatusConflict)
				case "malformed":
					_, err := w.Write([]byte(`{`))
					require.NoError(t, err)
				case "wrong identity":
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": uuid.New(), "traits": map[string]string{"email": "new@example.test"}}))
				case "wrong email":
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": id, "traits": map[string]string{"email": "other@example.test"}}))
				default:
					t.Error("unexpected provider write")
				}
			}))
			t.Cleanup(server.Close)
			updated, err := kratos.NewClient(server.URL, server.URL).ChangeEmail(context.Background(), id, "old@example.test", "new@example.test")
			require.Error(t, err)
			require.Nil(t, updated)
			if scenario == "stale" || scenario == "read unavailable" {
				require.Zero(t, patches)
			}
		})
	}
}

// An address the provider already holds verified is left alone: nothing is written.
func TestChangeEmailLeavesAVerifiedAddressAlone(t *testing.T) {
	id := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method, "no provider write")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": id, "traits": map[string]string{"email": "new@example.test"},
			"verifiable_addresses": []map[string]any{{"value": "new@example.test", "verified": true}}}))
	}))
	t.Cleanup(server.Close)
	updated, err := kratos.NewClient(server.URL, server.URL).ChangeEmail(context.Background(), id, "old@example.test", "new@example.test")
	require.NoError(t, err)
	require.Equal(t, "new@example.test", updated.Email)
}

// An address the provider already holds, unverified, is written again with its verification: a retry of a change that the
// provider left unverified completes with the address verified, and a provider that still leaves it unverified fails it by
// name.
func TestChangeEmailWritesAnAddressTheProviderHoldsUnverified(t *testing.T) {
	for _, verifies := range []bool{true, false} {
		t.Run(map[bool]string{true: "verified by the write", false: "left unverified again"}[verifies], func(t *testing.T) {
			id := uuid.New()
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record := map[string]any{"id": id, "traits": map[string]string{"email": "new@example.test"},
					"verifiable_addresses": []map[string]any{{"value": "new@example.test", "verified": false}}}
				if r.Method == http.MethodPatch {
					patches++
					record["verifiable_addresses"] = []map[string]any{{"value": "new@example.test", "verified": verifies}}
				}
				require.NoError(t, json.NewEncoder(w).Encode(record))
			}))
			t.Cleanup(server.Close)
			updated, err := kratos.NewClient(server.URL, server.URL).ChangeEmail(context.Background(), id, "new@example.test", "new@example.test")
			require.Equal(t, 1, patches, "the unverified address is written again")
			if !verifies {
				require.ErrorIs(t, err, identity.ErrEmailUnverified)
				require.ErrorIs(t, err, domain.ErrConflict)
				return
			}
			require.NoError(t, err)
			require.True(t, updated.EmailVerified)
		})
	}
}

func TestInvalidateSessionsUsesSharedAdminEndpoint(t *testing.T) {
	id := uuid.New()
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodDelete, r.Method)
				require.Equal(t, "/admin/identities/"+id.String()+"/sessions", r.URL.Path)
				w.WriteHeader(status)
			}))
			t.Cleanup(server.Close)
			err := kratos.NewClient(server.URL, server.URL).InvalidateSessions(context.Background(), id)
			if status == http.StatusServiceUnavailable {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotErrorIs(t, err, domain.ErrNotFound)
		})
	}
}
