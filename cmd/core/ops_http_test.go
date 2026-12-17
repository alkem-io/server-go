package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestDeleteProviderIdentityOverGraphQL(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	capture := testkit.KratosCapture(t)
	provider := kratos.NewClient(capture.AdminURL, capture.PublicURL)
	id := runtimeProviderIdentity(t, capture.AdminURL, "unprovisioned@example.test")
	bound := runtimeProviderIdentity(t, capture.AdminURL, "provisioned@example.test")
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, bound.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin'),($2,platform_id(),'support')`, f.admin, f.member)
	require.NoError(t, err)

	grant := uuid.New()
	var revoke atomic.Int32
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const consents = "/admin/oauth2/auth/sessions/consent"
		switch {
		case r.URL.Path == "/admin/oauth2/auth/sessions/login" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == consents && r.Method == http.MethodGet && r.URL.Query().Get("subject") == id.String():
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"consent_request": map[string]uuid.UUID{"consent_request_id": grant}}})
		case r.URL.Path == consents && r.Method == http.MethodDelete && r.URL.Query().Get("consent_request_id") == strings.ReplaceAll(grant.String(), "-", ""):
			if revoke.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hydra.Close)
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL, cfg.Identity.HydraAdminURL = capture.AdminURL, capture.PublicURL, hydra.URL
	services, err := buildSpacesServices(ctx, f.pool, f.store, cfg, zap.NewNop())
	require.NoError(t, err)
	router := spacesRouterFixture(t)
	router.private = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg}, Directives: resolver.Directives(),
	}), false, false)
	f.served, err = buildRouter(ctx, router)
	require.NoError(t, err)

	const mutation = `mutation($args:JSON){ops(command:"delete-identity",args:$args){command ok auditEntryId}}`
	var data struct {
		Ops struct {
			Command      string
			OK           bool
			AuditEntryID uuid.UUID
		}
	}
	remove := func(caller uuid.UUID, providerID any) []string {
		return f.call(t, caller, mutation, map[string]any{"args": map[string]any{"kratosId": providerID}}, &data)
	}
	require.Equal(t, []string{"VALIDATION"}, remove(f.admin, "invalid"))
	require.Equal(t, []string{"FORBIDDEN"}, remove(f.member, id))
	require.Equal(t, []string{"CONFLICT"}, remove(f.admin, bound))
	_, err = provider.Identity(ctx, id)
	require.NoError(t, err)
	_, err = provider.Identity(ctx, bound)
	require.NoError(t, err)
	require.Zero(t, revoke.Load())

	require.Equal(t, []string{"UNAVAILABLE"}, remove(f.admin, id))
	_, err = provider.Identity(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	var receipts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE action='delete-identity'`).Scan(&receipts))
	require.Zero(t, receipts)

	require.Empty(t, remove(f.admin, id))
	require.Equal(t, "delete-identity", data.Ops.Command)
	require.True(t, data.Ops.OK)
	require.EqualValues(t, 2, revoke.Load())
	var initiator, effective, subject uuid.UUID
	var category, action, outcome string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT initiator_id,effective_actor_id,subject_id,category,action,outcome
 FROM audit_entry WHERE id=$1`, data.Ops.AuditEntryID).Scan(&initiator, &effective, &subject, &category, &action, &outcome))
	require.Equal(t, f.admin, initiator)
	require.Equal(t, f.admin, effective)
	require.Equal(t, id, subject)
	require.Equal(t, "platform_operations", category)
	require.Equal(t, "delete-identity", action)
	require.Equal(t, "identity_deleted", outcome)
}
