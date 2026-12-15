package app

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Open registration judges no app, host or scheme; it refuses only what could carry credentials or break the code
// flow, and identical metadata names one client.
func TestOpenRegistrationRefusesOnlyHarm(t *testing.T) {
	tpl := &HydraClient{GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}}
	base := func(redirects ...string) *ClientRegistration {
		return &ClientRegistration{TokenEndpointAuthMethod: "none", ClientURI: "https://example.com/", RedirectURIs: redirects}
	}
	for name, m := range map[string]*ClientRegistration{
		"custom scheme of any host": base("com.other.app:/cb"),
		"https on any host":         base("https://elsewhere.example/cb"),
		"loopback":                  base("http://127.0.0.1:8123/cb"),
		"opaque custom URI":         base("org.example.app:callback"),
		"no client_uri":             {RedirectURIs: []string{"https://a.example/cb"}},
		"auth method defaults none": {ClientURI: "https://a.example", RedirectURIs: []string{"https://a.example/cb"}},
	} {
		require.Empty(t, m.refusal(tpl), name)
	}
	for name, m := range map[string]*ClientRegistration{
		"confidential client":       {TokenEndpointAuthMethod: "client_secret_basic", RedirectURIs: []string{"https://a.example/cb"}},
		"credentials in a redirect": base("https://user:secret@a.example/cb"),
		"fragment in a redirect":    base("https://a.example/cb#x"),
		"relative redirect":         base("/cb"),
		"unparsable redirect":       base("https://a.example/%zz"),
		"no redirect":               base(),
		"credentials in client_uri": {TokenEndpointAuthMethod: "none", ClientURI: "https://u:p@a.example", RedirectURIs: []string{"https://a.example/cb"}}, //nolint:gosec // refused fixture, no real credential
		"implicit flow":             {TokenEndpointAuthMethod: "none", ResponseTypes: []string{"token"}, RedirectURIs: []string{"https://a.example/cb"}},
		"client credentials grant":  {TokenEndpointAuthMethod: "none", GrantTypes: []string{"client_credentials"}, RedirectURIs: []string{"https://a.example/cb"}},
	} {
		require.NotEmpty(t, m.refusal(tpl), name)
	}

	one := &ClientRegistration{ClientName: "Element X", RedirectURIs: []string{"b:/", "a:/"}, GrantTypes: []string{"refresh_token", "authorization_code"}}
	same := &ClientRegistration{ClientName: "Element X", RedirectURIs: []string{"a:/", "b:/"}, GrantTypes: []string{"authorization_code", "refresh_token"}}
	other := &ClientRegistration{ClientName: "Element X nightly", RedirectURIs: []string{"a:/", "b:/"}, GrantTypes: []string{"authorization_code", "refresh_token"}}
	require.Equal(t, one.clientID(), same.clientID(), "order does not matter")
	require.NotEqual(t, one.clientID(), other.clientID())
	require.Regexp(t, `^matrix-[0-9a-f]{32}$`, one.clientID())
}
