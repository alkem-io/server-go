package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestStartupFailsWhenHydraRejectsClientReconciliation(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())))
	require.NoError(t, err)
	store.SetRegistry(registry)
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"client_id":"alkemio-web-go","client_name":"Alkemio Web (Go BFF)","redirect_uris":["https://elsewhere.test/cb"]}`)
	}))
	defer hydra.Close()
	cfg := &config.Config{}
	cfg.Identity.Enabled = true
	cfg.Identity.OIDC.ClientID = "alkemio-web-go"
	cfg.Identity.PublicBaseURL = "http://core.test"
	cfg.Identity.HydraAdminURL = hydra.URL
	cfg.Identity.OIDCPlaceholders = map[string]string{"public_origin": "http://core.test", "synapse_public_url": "http://synapse.test",
		"synapse_client_secret": "s3cret", "element_web_origin": "http://element.test"}
	_, err = buildIdentityRuntime(ctx, cfg, store, postgres.NewIdentityLookups(pgscope.NewIdentityQueries(pgscope.New(pool)), store), zap.NewNop())
	require.ErrorContains(t, err, "hydra PUT /admin/clients/alkemio-web-go: unexpected status 502")
}
