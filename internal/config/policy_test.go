package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestLazyLoadingIsOffUnlessTheDeploymentEnablesIt(t *testing.T) {
	t.Setenv("KRATOS_OIDC_ENABLED_PROVIDERS", "")
	enabled, known := DefaultCorePolicy().Public.Features["lazy-loading"]
	require.True(t, known)
	require.False(t, enabled)

	var document yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(`
geo: {enabled: false, endpoint: "http://localhost:3000/api/public/rest/geo"}
features: {lazy-loading: true}
`), &document))
	var cfg Config
	require.NoError(t, loadCorePolicy(&Inputs{values: map[string]yaml.Node{"public": *document.Content[0]}}, &cfg))
	require.True(t, cfg.Policy.Public.Features["lazy-loading"])
	require.True(t, cfg.Policy.Public.Features["memo"])
}

func TestHubSubdomainRedirectRequiresDeploymentConfiguration(t *testing.T) {
	t.Setenv("KRATOS_OIDC_ENABLED_PROVIDERS", "")
	enabled, known := DefaultCorePolicy().Public.Features["hub-subdomains"]
	require.True(t, known)
	require.False(t, enabled)

	var document yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("features: {hub-subdomains: true}"), &document))
	var cfg Config
	require.NoError(t, loadCorePolicy(&Inputs{values: map[string]yaml.Node{"public": *document.Content[0]}}, &cfg))
	require.True(t, cfg.Policy.Public.Features["hub-subdomains"])
}

func TestMentionableActorKindsUsesDeploymentList(t *testing.T) {
	t.Setenv("KRATOS_OIDC_ENABLED_PROVIDERS", "")
	require.Equal(t, []string{"user", "organization", "virtual_contributor", "guest"}, DefaultCorePolicy().Matrix.MentionableActorKinds)
	for _, test := range []struct {
		value string
		want  []string
	}{
		{value: "[space, guest]", want: []string{"space", "guest"}},
		{value: "[]", want: []string{}},
	} {
		var document yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte("mentionable_actor_kinds: "+test.value), &document))
		var cfg Config
		require.NoError(t, loadCorePolicy(&Inputs{values: map[string]yaml.Node{"matrix": *document.Content[0]}}, &cfg))
		require.Equal(t, test.want, cfg.Policy.Matrix.MentionableActorKinds)
	}
}
