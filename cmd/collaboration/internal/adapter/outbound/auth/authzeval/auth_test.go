package authzeval

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestCoreAuthorization(t *testing.T) {
	document, actor := uuid.New(), uuid.New()
	for _, test := range []struct {
		name      string
		actor     uuid.UUID
		privilege model.Privilege
		wire      string
		status    int
		body      string
		allowed   bool
		fails     bool
	}{
		{"reader", actor, model.PrivilegeRead, "READ", 200, `{"allowed":true}`, true, false},
		{"anonymous", uuid.Nil, model.PrivilegeRead, "READ", 200, `{"allowed":true}`, true, false},
		{"denied edit", actor, model.PrivilegeUpdateContent, "UPDATE_CONTENT", 403, `{"code":"FORBIDDEN"}`, false, false},
		{"truncated verdict", actor, model.PrivilegeRead, "READ", 200, `{"allowed":true`, false, true},
		{"Core unavailable", actor, model.PrivilegeRead, "READ", 503, `{"code":"UNAVAILABLE"}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var check app.EntityAuthzCheckRequest
				if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
					t.Error(err)
				}
				requester := test.actor
				if requester == uuid.Nil {
					requester = entity.AnonymousActorID
				}
				if r.URL.Path != "/internal/authz/entity" || check.Entity != document || check.Actor != requester || check.Privilege != test.wire ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("wrong Core check: %s %+v", r.URL.Path, check)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			server.Config.Protocols = new(http.Protocols)
			server.Config.Protocols.SetUnencryptedHTTP2(true)
			server.Start()
			defer server.Close()
			core, err := corehttp.NewFileCoreClient(server.URL)
			require.NoError(t, err)
			defer core.Close()
			adapter := New(core)
			for range 2 {
				result, err := adapter.Evaluate(t.Context(), model.Identity{ActorID: &test.actor}, model.DocumentID(document.String()), test.privilege)
				require.Equal(t, test.fails, err != nil)
				require.Equal(t, test.allowed, result.Allowed)
			}
			result, err := adapter.Evaluate(t.Context(), model.Identity{}, model.DocumentID(document.String()), model.PrivilegeRead)
			require.Error(t, err)
			require.False(t, result.Allowed)
		})
	}
}

func TestAdmissionAfterLiveAccessFailure(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/authz/live-access" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	core, err := corehttp.NewFileCoreClient(server.URL)
	require.NoError(t, err)
	defer core.Close()
	adapter := New(core)

	document, actor := uuid.New(), uuid.New()
	_, err = adapter.LiveAccess(t.Context(), domain.LiveAccessRequest{
		Scope: domain.AccessScope{Kind: "actor", ID: actor},
		Pairs: []domain.LiveAccessPair{{Document: document, Actor: actor}},
	})
	require.Error(t, err)
	admission, err := adapter.Evaluate(t.Context(), model.Identity{ActorID: &actor}, model.DocumentID(document.String()), model.PrivilegeRead)
	require.NoError(t, err)
	require.True(t, admission.Allowed)
}

// TestFailedVerdictsDoNotRefuseTheNextJoin: no circuit breaker stands between a
// join and Core. Three failed verdict calls in a row are followed at once by an
// admitted join when Core answers again.
func TestFailedVerdictsDoNotRefuseTheNextJoin(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"UNAVAILABLE"}`))
			return
		}
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	core, err := corehttp.NewFileCoreClient(server.URL)
	require.NoError(t, err)
	defer core.Close()
	adapter := New(core)

	document, actor := uuid.New(), uuid.New()
	for range 3 {
		_, err := adapter.Evaluate(t.Context(), model.Identity{ActorID: &actor}, model.DocumentID(document.String()), model.PrivilegeRead)
		require.Error(t, err)
	}
	admission, err := adapter.Evaluate(t.Context(), model.Identity{ActorID: &actor}, model.DocumentID(document.String()), model.PrivilegeRead)
	require.NoError(t, err)
	require.True(t, admission.Allowed)
	require.Equal(t, int32(4), calls.Load(), "every verdict must reach Core")
}
