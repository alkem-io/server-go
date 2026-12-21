package postgres

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestPublicConfigRestrictedRuntimeAndAnonymousHTTP(t *testing.T) {
	t.Parallel()
	ctx, owner, _, binding, email := captureFixture(t)
	// One database role: the server runs on the owner's connection.
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	store := NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy())
	_, err = runtime.Exec(ctx, `UPDATE entity_attribute a SET value=jsonb_set(a.value,'{iframe_allowlist}','["https://embed.example.test"]')
	 FROM attribute_type t WHERE a.attribute_type_id=t.id AND a.entity_id=platform_id() AND t.namespace='core' AND t.name='platform_settings'`)
	require.NoError(t, err)
	declaration, err := store.LoadPublicConfig(ctx)
	require.NoError(t, err)
	raw, err := json.Marshal(declaration)
	require.NoError(t, err)
	require.NotContains(t, string(raw), binding.ActorID.String())
	require.NotContains(t, string(raw), email)
	require.NotContains(t, string(raw), "notificationEmailBlacklist")
	require.Equal(t, []string{"https://embed.example.test"}, declaration.IframeAllowlist)
	options := app.ConfigOptions{
		Authentication: app.ConfigAuthentication{KratosPublicURL: "https://platform.test/ory/kratos/public"},
		AuthProviders:  []string{},
		Links:          json.RawMessage(`[{"key":"terms","url":"https://public.test/terms"},{"key":"privacy","url":"https://public.test/privacy"},{"key":"support","url":"https://public.test/support"},{"key":"documentation","url":"https://public.test/docs"},{"key":"domain","url":"https://platform.test"}]`),
	}
	service, err := app.NewPublicConfig(t.Context(), NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy()), options)
	require.NoError(t, err)
	require.NotNil(t, service)
	links := make([]app.ConfigLink, 0, 8)
	require.NoError(t, json.Unmarshal(options.Links, &links))
	for _, key := range []string{"security", "about", "landing"} {
		links = append(links, app.ConfigLink{Key: key, URL: "https://public.test/" + key})
	}
	options.Links, err = json.Marshal(links)
	require.NoError(t, err)
	service, err = app.NewPublicConfig(t.Context(), NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy()), options)
	require.NoError(t, err)
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{Config: service}}, Directives: resolver.Directives()})
	handler := middleware.Auth(middleware.AuthConfig{}, zap.NewNop(), graphadapter.NewServer(executable, true, false))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/private/graphql", bytes.NewBufferString(
		`{"query":"query FoundationPublic {config{platformId languages defaultLanguage features legal:links{key url} authentication{kratosPublicUrl} authProviders iframeAllowlist telemetry{environment sentry{enabled}} geo{enabled} versions{server} storage{maxFileSize allowedMime}}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Data struct {
			Config struct {
				app.ConfigDocument
				Legal []app.ConfigLink `json:"legal"`
			} `json:"config"`
		} `json:"data"`
		Errors     json.RawMessage `json:"errors"`
		Extensions struct {
			SQLQueries int `json:"sqlQueries"`
		} `json:"extensions"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	require.Equal(t, entity.PlatformID, result.Data.Config.PlatformID)
	require.Equal(t, "en", result.Data.Config.DefaultLanguage)
	require.Contains(t, result.Data.Config.Languages, "nl")
	require.Equal(t, links, result.Data.Config.Legal)
	require.Equal(t, options.Authentication, result.Data.Config.Authentication)
	require.Equal(t, declaration.IframeAllowlist, result.Data.Config.IframeAllowlist)
	require.JSONEq(t, `null`, string(result.Data.Config.Telemetry))
	require.JSONEq(t, `null`, string(result.Data.Config.Geo))
	require.JSONEq(t, `null`, string(result.Data.Config.Versions))
	var storage app.ConfigStorageLimits
	require.NoError(t, runtime.QueryRow(ctx, `SELECT default_allowed_mime,(options#>>'{storage,default_bucket,max_file_size}')::bigint
	 FROM entity_type_config WHERE entity_type='user'`).Scan(&storage.AllowedMime, &storage.MaxFileSize))
	require.NotEmpty(t, storage.AllowedMime)
	require.Positive(t, storage.MaxFileSize)
	require.Equal(t, storage, result.Data.Config.Storage)
	require.Zero(t, result.Extensions.SQLQueries)

	refuseLinks := func(t *testing.T, configured []app.ConfigLink, message string) {
		t.Helper()
		candidate := options
		var err error
		candidate.Links, err = json.Marshal(configured)
		require.NoError(t, err)
		service, err := app.NewPublicConfig(t.Context(), NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy()), candidate)
		require.ErrorContains(t, err, message)
		require.Nil(t, service)
	}
	// The legacy optional links are declared again and accepted; an undeclared
	// or repeated key is still refused.
	for _, key := range []string{"blog", "feedback", "forumreleases", "impact", "foundation", "opensource", "inspiration", "innovationLibrary", "releases", "help", "community", "newuser", "tips", "aup"} {
		t.Run("declared "+key, func(t *testing.T) {
			candidate := options
			raw, err := json.Marshal(append(slices.Clone(links), app.ConfigLink{Key: key, URL: "https://public.test/" + key}))
			require.NoError(t, err)
			candidate.Links = raw
			service, err := app.NewPublicConfig(t.Context(), NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy()), candidate)
			require.NoError(t, err)
			require.NotNil(t, service)
		})
	}
	for name, extra := range map[string]app.ConfigLink{
		"undeclared": {Key: "undeclared", URL: "https://public.test/undeclared"},
		"duplicate":  {Key: "terms", URL: "https://public.test/terms-again"},
	} {
		t.Run(name, func(t *testing.T) {
			refuseLinks(t, append(slices.Clone(links), extra), "unknown or duplicate link")
		})
	}
	for _, key := range []string{"domain", "terms", "support", "privacy", "documentation"} {
		t.Run("required "+key, func(t *testing.T) {
			configured := slices.DeleteFunc(slices.Clone(links), func(link app.ConfigLink) bool { return link.Key == key })
			refuseLinks(t, configured, "required link "+key+" missing")
		})
	}
	for _, origin := range []string{"https://platform.test/path", "https://platform.test?query=value", "https://platform.test#fragment", "https://user@platform.test"} {
		t.Run("invalid origin "+origin, func(t *testing.T) {
			configured := slices.Clone(links)
			for i := range configured {
				if configured[i].Key == "domain" {
					configured[i].URL = origin
				}
			}
			refuseLinks(t, configured, "config link domain")
		})
	}
}

func TestPublicConfigServesThePlatformLogo(t *testing.T) {
	t.Parallel()
	ctx, owner, _, _, _ := captureFixture(t)
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	store := NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy())
	declaration, err := store.LoadPublicConfig(ctx)
	require.NoError(t, err)
	require.Empty(t, declaration.Logo)

	_, err = runtime.Exec(ctx, `UPDATE entity_attribute a SET value=jsonb_set(a.value,'{logo}','"halloween"')
	 FROM attribute_type t WHERE a.attribute_type_id=t.id AND a.entity_id=platform_id() AND t.namespace='core' AND t.name='platform_settings'`)
	require.NoError(t, err)
	declaration, err = store.LoadPublicConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, "halloween", declaration.Logo)

	options := app.ConfigOptions{
		Authentication: app.ConfigAuthentication{KratosPublicURL: "https://platform.test/ory/kratos/public"},
		AuthProviders:  []string{},
		Links:          json.RawMessage(`[{"key":"terms","url":"https://public.test/terms"},{"key":"privacy","url":"https://public.test/privacy"},{"key":"support","url":"https://public.test/support"},{"key":"documentation","url":"https://public.test/docs"},{"key":"domain","url":"https://platform.test"}]`),
	}
	service, err := app.NewPublicConfig(t.Context(), store, options)
	require.NoError(t, err)
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{Config: service}}, Directives: resolver.Directives()})
	handler := middleware.Auth(middleware.AuthConfig{}, zap.NewNop(), graphadapter.NewServer(executable, true, false))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/private/graphql", bytes.NewBufferString(`{"query":"query PublicLogo {config{logo}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Data struct {
			Config struct {
				Logo string `json:"logo"`
			} `json:"config"`
		} `json:"data"`
		Errors     json.RawMessage `json:"errors"`
		Extensions struct {
			SQLQueries int `json:"sqlQueries"`
		} `json:"extensions"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	require.Equal(t, "halloween", result.Data.Config.Logo)
	require.Zero(t, result.Extensions.SQLQueries)
}
