package graphql_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
)

func publicConfigNotificationCatalogue(t *testing.T, pool *pgxpool.Pool) {
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	options := configTestOptions()
	publicKey := "fixture-vapid-public-key"
	options.VAPIDPublicKey = &publicKey
	configuration, err := app.NewPublicConfig(t.Context(), store, options)
	require.NoError(t, err)
	services := &app.Services{Config: configuration}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()})
	server := graphadapter.NewServer(executable, false, false)
	query := `{"query":"{config{vapidPublicKey notificationKinds{type channels locked timing:debounce(channel:\"email\"){quiet max} inApp:debounce(channel:\"inapp\"){quiet max} push:debounce(channel:\"push\"){quiet max}}}}"}`
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", bytes.NewBufferString(query))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)

	type purpose struct {
		Type     string
		Channels []string
		Locked   []string
		Timing   app.NotificationTiming
		InApp    app.NotificationTiming
		Push     app.NotificationTiming
	}
	var result struct {
		Data struct {
			Config struct {
				VAPIDPublicKey    string
				NotificationKinds []purpose
			}
		}
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	require.Equal(t, publicKey, result.Data.Config.VAPIDPublicKey)
	require.Len(t, result.Data.Config.NotificationKinds, 52, response.Body.String())
	byType := make(map[string]purpose, len(result.Data.Config.NotificationKinds))
	for _, declaration := range result.Data.Config.NotificationKinds {
		byType[declaration.Type] = declaration
	}
	require.Equal(t, app.NotificationTiming{Quiet: 300, Max: 1800}, byType["user_conversation_message_direct"].Timing)
	require.Equal(t, app.NotificationTiming{Quiet: 1200, Max: 3600}, byType["user_conversation_message_group"].Timing)
	require.Equal(t, app.NotificationTiming{Quiet: 300}, byType["space_collaboration_callout_reaction"].Timing)
	require.Zero(t, byType["post_published"].Timing)
	require.ElementsMatch(t, []string{"email", "push"}, byType["user_conversation_message_direct"].Channels)
	require.Zero(t, byType["user_conversation_message_direct"].InApp)
	require.Equal(t, app.NotificationTiming{Quiet: 5, Max: 60}, byType["user_conversation_message_direct"].Push)
	require.Equal(t, app.NotificationTiming{Quiet: 5, Max: 120}, byType["user_conversation_message_group"].Push)
	require.Equal(t, []string{"email"}, byType["password_changed"].Locked)
	require.Zero(t, byType["password_changed"].Push)
	require.Equal(t, []string{"email"}, byType["second_factor_changed"].Locked)
	require.Zero(t, byType["second_factor_changed"].Push)
	for _, fixed := range []string{"identity_email_changed_old_address", "identity_email_changed_new_address", "space_community_invitation_user_platform", "organization_associate_invitation_user_platform"} {
		require.Equal(t, []string{"email"}, byType[fixed].Channels, fixed)
		require.Equal(t, []string{"email"}, byType[fixed].Locked, fixed)
	}
	require.Equal(t, []string{"inapp"}, byType["template_defaults_cleared"].Channels)
	require.Equal(t, []string{"inapp"}, byType["template_defaults_cleared"].Locked)
	require.ElementsMatch(t, []string{"inapp", "email", "push"}, byType["signup_welcome"].Locked)
	// A ring is pushed at once and is silenced by muting its room, not in the settings (#265).
	require.Equal(t, []string{"push"}, byType["user_conversation_call"].Channels)
	require.Equal(t, []string{"push"}, byType["user_conversation_call"].Locked)
	require.Zero(t, byType["user_conversation_call"].Push)
	// A Matrix pusher's per-event push follows its owner's Matrix push rules, not the settings (#375).
	require.Equal(t, []string{"push"}, byType["user_conversation_event"].Channels)
	require.Equal(t, []string{"push"}, byType["user_conversation_event"].Locked)
	require.Zero(t, byType["user_conversation_event"].Push)

	invalid := notificationHTTPFixture{handler: server}.request(t, uuid.Nil, `{config{notificationKinds{debounce(channel:"sms"){quiet}}}}`, nil)
	require.NotEmpty(t, invalid.Errors)
	require.Equal(t, "VALIDATION", invalid.Errors[0].Extensions.Code)
}
