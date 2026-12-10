package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func configTestOptions() app.ConfigOptions {
	return app.ConfigOptions{
		Matrix:         app.ConfigMatrix{HomeserverURL: "https://matrix.example.test", ServerName: "example.test", SessionBaseURL: "https://platform.example.test/api/matrix"},
		Authentication: app.ConfigAuthentication{KratosPublicURL: "https://example.test/kratos"},
		AuthProviders:  []string{},
		Links:          json.RawMessage(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`),
		Versions:       json.RawMessage(`{"server":"fixture"}`),
	}
}

func requireConfigFailure(t *testing.T, repository app.PublicConfigRepository, options app.ConfigOptions, cause string) {
	t.Helper()
	service, err := app.NewPublicConfig(t.Context(), repository, options)
	require.ErrorContains(t, err, cause)
	require.Nil(t, service, "malformed config must not return partial defaults")
	presented := adapter.ErrorPresenter(t.Context(), err)
	require.Equal(t, "INTERNAL", presented.Extensions["code"])
	require.Equal(t, "internal error", presented.Message)
}

func TestPublicConfigRejectsMissingDeploymentSources(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	options := configTestOptions()
	options.AuthProviders = nil
	requireConfigFailure(t, store, options, "authProviders")
	options.AuthProviders = []string{""}
	requireConfigFailure(t, store, options, "authProviders")
	options = configTestOptions()
	options.Authentication.Issuer = "https://credentials@example.test"
	requireConfigFailure(t, store, options, "config authentication issuer: invalid public URL")
	options = configTestOptions()
	options.Links = nil
	requireConfigFailure(t, store, options, "links")
	_, err := pool.Exec(t.Context(), `UPDATE entity_attribute e SET value=e.value-'iframe_allowlist'
 FROM attribute_type a WHERE a.id=e.attribute_type_id AND e.entity_id=platform_id()
  AND a.namespace='core' AND a.name='platform_settings'`)
	require.NoError(t, err)
	requireConfigFailure(t, store, configTestOptions(), "iframeAllowlist")
}

func TestPublicConfigRejectsMalformedAssistantChoice(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	baseline, err := app.NewPublicConfig(t.Context(), store, configTestOptions())
	require.NoError(t, err)
	document, err := baseline.Config(t.Context())
	require.NoError(t, err)
	require.Len(t, document.AssistantCapabilities, 11)
	_, err = pool.Exec(t.Context(), `INSERT INTO choice(choice_set_id,value) SELECT v.id,'malformed-assistant'
 FROM choice_set v JOIN attribute_type a ON a.id=v.attribute_type_id
 WHERE a.namespace='core' AND a.name='assistant_capabilities' AND v.owner_entity_id IS NULL AND v.name='default'`)
	require.NoError(t, err)
	requireConfigFailure(t, store, configTestOptions(), "assistant capability \"malformed-assistant\" requires a name and display_name")
}
