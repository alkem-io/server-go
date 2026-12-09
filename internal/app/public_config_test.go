package app_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type publicConfigRepository struct {
	document app.ConfigDocument
	err      error
	loads    int
}

func (r *publicConfigRepository) LoadPublicConfig(context.Context) (app.ConfigDocument, error) {
	r.loads++
	return r.document, r.err
}

func publicConfigInputs() (*publicConfigRepository, app.ConfigOptions) {
	repository := &publicConfigRepository{document: app.ConfigDocument{
		PlatformID: uuid.New(), IframeAllowlist: []string{}, Languages: []string{"en", "nl"}, DefaultLanguage: "nl", Features: json.RawMessage(`{"landing-page":false}`),
	}}
	return repository, app.ConfigOptions{
		Authentication: app.ConfigAuthentication{KratosPublicURL: "https://platform.test/ory/kratos/public"},
		AuthProviders:  []string{"Ory Kratos Config"},
		Links:          json.RawMessage(`[{"key":"terms","url":"https://public.test/terms"},{"key":"privacy","url":"https://public.test/privacy"},{"key":"support","url":"https://public.test/support"},{"key":"documentation","url":"https://public.test/docs"},{"key":"domain","url":"https://platform.test"}]`),
	}
}

func TestPublicConfigLoadsAndValidatesOncePerStartup(t *testing.T) {
	repository, options := publicConfigInputs()
	service, err := app.NewPublicConfig(t.Context(), repository, options)
	require.NoError(t, err)
	document, err := service.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, repository.document.PlatformID, document.PlatformID)
	require.Equal(t, []string{"en", "nl"}, document.Languages)
	require.Equal(t, "nl", document.DefaultLanguage)
	require.JSONEq(t, string(options.Links), string(document.Links))
	require.Equal(t, options.Authentication, document.Authentication)
	require.Nil(t, document.Telemetry)
	require.Nil(t, document.Geo)
	require.Nil(t, document.Versions)
	repository.document.DefaultLanguage = "en"
	repository.err = domain.ErrUnavailable
	document, err = service.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, "nl", document.DefaultLanguage)
	require.Equal(t, 1, repository.loads)

	repository.err = nil
	restarted, err := app.NewPublicConfig(t.Context(), repository, options)
	require.NoError(t, err)
	document, err = restarted.Config(t.Context())
	require.NoError(t, err)
	require.Equal(t, "en", document.DefaultLanguage)
	require.Equal(t, 2, repository.loads)
}

func TestPublicConfigRequiresItsActualDeclaredLegalAndOriginLinks(t *testing.T) {
	for _, raw := range []string{
		"", `null`, `42`, `[]`,
		`[{"key":"terms","url":"https://public.test/terms"}]`,
		`[{"key":"terms","url":"javascript:alert(1)"},{"key":"privacy","url":"https://public.test/privacy"}]`,
		`[{"key":"terms","url":"https://public.test/terms"},{"key":"privacy","url":"#"}]`,
		`[{"key":"terms","url":"https://public.test/terms"},{"key":"terms","url":"https://public.test/terms"},{"key":"privacy","url":"https://public.test/privacy"}]`,
	} {
		t.Run(raw, func(t *testing.T) {
			repository, options := publicConfigInputs()
			options.Links = json.RawMessage(raw)
			service, err := app.NewPublicConfig(t.Context(), repository, options)
			require.ErrorContains(t, err, "link")
			require.Nil(t, service)
		})
	}
}

func TestPublicConfigRequiresAuthoredDestinationOnlyWhenLandingIsEnabled(t *testing.T) {
	repository, options := publicConfigInputs()
	repository.document.Features = json.RawMessage(`{"landing-page":true}`)
	service, err := app.NewPublicConfig(t.Context(), repository, options)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Nil(t, service)
	links := make([]app.ConfigLink, 0, 6)
	require.NoError(t, json.Unmarshal(options.Links, &links))
	links = append(links, app.ConfigLink{Key: "landing", URL: "https://public.test/existing/path"})
	options.Links, err = json.Marshal(links)
	require.NoError(t, err)
	service, err = app.NewPublicConfig(t.Context(), repository, options)
	require.NoError(t, err)
	document, err := service.Config(t.Context())
	require.NoError(t, err)
	require.Contains(t, string(document.Links), "https://public.test/existing/path")
}

func TestPublicConfigRefusesUnusableDeploymentOrUnavailableSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*app.ConfigOptions)
	}{
		{"provider URL", func(options *app.ConfigOptions) { options.Authentication.KratosPublicURL = "#" }},
		{"missing providers", func(options *app.ConfigOptions) { options.AuthProviders = nil }},
		{"empty provider", func(options *app.ConfigOptions) { options.AuthProviders = []string{""} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository, options := publicConfigInputs()
			tc.change(&options)
			service, err := app.NewPublicConfig(t.Context(), repository, options)
			require.Error(t, err)
			require.Nil(t, service)
		})
	}
	repository, options := publicConfigInputs()
	repository.err = domain.ErrUnavailable
	service, err := app.NewPublicConfig(t.Context(), repository, options)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Nil(t, service)
}
