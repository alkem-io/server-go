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
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestChangeEmailUsesSharedIdentityProtocolAndVerification(t *testing.T) {
	for _, verification := range []string{"confirmed", "unavailable", "absent address"} {
		t.Run(verification, func(t *testing.T) {
			id := uuid.New()
			stamp := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/admin/identities/"+id.String(), r.URL.Path)
				if r.Method == http.MethodGet {
					require.Empty(t, r.URL.Query())
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": id, "traits": map[string]string{"email": "old@example.test"}}))
					return
				}
				require.Equal(t, http.MethodPatch, r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var operations []map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&operations))
				patches++
				if patches == 1 {
					require.Equal(t, []map[string]any{{"op": "replace", "path": "/traits/email", "value": "new@example.test"}}, operations)
					response := map[string]any{"id": id, "state": "active", "updated_at": stamp,
						"traits": map[string]any{"email": "new@example.test", "accepted_terms": true, "name": map[string]string{"first": "Ann", "last": "Lee"}}}
					response["credentials"] = map[string]any{"oidc": map[string]any{"identifiers": []string{"apple:old", "partner-SSO:one"}}}
					if verification != "absent address" {
						response["verifiable_addresses"] = []map[string]any{{"value": "other@example.test"}, {"value": "NEW@example.test", "verified": false}}
					}
					require.NoError(t, json.NewEncoder(w).Encode(response))
					return
				}
				require.Len(t, operations, 3)
				require.Equal(t, "/verifiable_addresses/1/verified", operations[0]["path"])
				require.Equal(t, true, operations[0]["value"])
				require.Equal(t, "completed", operations[1]["value"])
				_, err := time.Parse(time.RFC3339Nano, operations[2]["value"].(string))
				require.NoError(t, err)
				if verification == "unavailable" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			t.Cleanup(server.Close)
			logs, entries := observer.New(zap.WarnLevel)
			client := kratos.NewClient(server.URL, server.URL, "partner-SSO")
			client.Logger = zap.New(logs)
			updated, err := client.ChangeEmail(context.Background(), id, "old@example.test", "new@example.test")
			require.NoError(t, err)
			require.Equal(t, id, updated.ID)
			require.Equal(t, "new@example.test", updated.Email)
			require.Equal(t, "Ann", updated.FirstName)
			require.Equal(t, []string{"partner-SSO"}, updated.OIDCProviders)
			require.Equal(t, new(true), updated.Terms)
			require.Equal(t, stamp, updated.UpdatedAt)
			require.False(t, updated.EmailVerified, "the returned observation does not invent verification after a best-effort write")
			if verification == "confirmed" {
				require.Zero(t, entries.Len())
			} else {
				require.Equal(t, 1, entries.Len())
			}
			if verification == "absent address" {
				require.Equal(t, 1, patches)
			} else {
				require.Equal(t, 2, patches)
			}
		})
	}
}

func TestChangeEmailRejectsStaleOrUnconfirmedProviderValues(t *testing.T) {
	for _, scenario := range []string{"stale", "already desired", "read unavailable", "patch unavailable", "conflict", "malformed", "wrong identity", "wrong email"} {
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
					switch scenario {
					case "stale":
						email = "other@example.test"
					case "already desired":
						email = "new@example.test"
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
			if scenario == "already desired" {
				require.NoError(t, err)
				require.Equal(t, "new@example.test", updated.Email)
			} else {
				require.Error(t, err)
				require.Nil(t, updated)
			}
			if scenario == "stale" || scenario == "already desired" || scenario == "read unavailable" {
				require.Zero(t, patches)
			}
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
