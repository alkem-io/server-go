package graphql_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type notificationHTTPFixture struct {
	pool    *pgxpool.Pool
	handler http.Handler
}

func newNotificationHTTPFixture(t *testing.T) notificationHTTPFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	services := &app.Services{
		Notifications: &app.NotificationService{Repo: store.Notifications()},
		Settings:      &app.SettingsService{Tx: store},
		Viewer:        &app.ViewerService{Reader: store, Accounts: store},
		Boot:          &app.BootService{Reader: reader, Repository: store},
		Subtree:       reader,
	}
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	})
	return notificationHTTPFixture{pool: pool, handler: graphadapter.NewServer(executable, false, false)}
}

func (f notificationHTTPFixture) user(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := testkit.SeedUserGraph(t.Context(), f.pool, &user.User{Email: uuid.NewString() + "@example.test", FirstName: "Notification", LastName: "User"}, "Notification User")
	require.NoError(t, err)
	return id
}

type notificationGraphResponse struct {
	Data   map[string]json.RawMessage
	Errors []struct {
		Message    string
		Extensions struct{ Code string }
	}
}

func (f notificationHTTPFixture) request(t *testing.T, actor uuid.UUID, query string, variables map[string]any) notificationGraphResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == uuid.Nil})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	var result notificationGraphResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func (r notificationGraphResponse) read(t *testing.T, field string, into any) {
	t.Helper()
	require.Empty(t, r.Errors)
	require.NoError(t, json.Unmarshal(r.Data[field], into))
}

const subscribePushMutation = `mutation($transport:String!,$endpoint:String!,$keys:JSON) {
  subscribePush(transport:$transport,endpoint:$endpoint,keys:$keys){id transport status userAgent}
}`

func (f notificationHTTPFixture) subscribe(t *testing.T, actor uuid.UUID, transport, endpoint string, keys any) model.PushSubscription {
	t.Helper()
	var device model.PushSubscription
	f.request(t, actor, subscribePushMutation, map[string]any{"transport": transport, "endpoint": endpoint, "keys": keys}).read(t, "subscribePush", &device)
	require.NotEqual(t, uuid.Nil, device.ID)
	require.Equal(t, transport, device.Transport)
	return device
}

func (f notificationHTTPFixture) devices(t *testing.T, actor uuid.UUID) []model.PushSubscription {
	t.Helper()
	var result struct{ PushSubscriptions []model.PushSubscription }
	f.request(t, actor, `{viewer{pushSubscriptions{id transport status userAgent}}}`, nil).read(t, "viewer", &result)
	return result.PushSubscriptions
}

const disablePushMutation = `mutation($id:UUID!){unsubscribePush(id:$id)}`
const enablePushMutation = `mutation($id:UUID!){enablePush(id:$id)}`

func TestNotificationPushDevicesOverHTTP(t *testing.T) {
	t.Run("Browser", func(t *testing.T) {
		f := newNotificationHTTPFixture(t)
		owner, other := f.user(t), f.user(t)
		keys := app.WebPushKeys{Auth: "dGVzdC1hdXRo", P256DH: "dGVzdC1wdWJsaWMta2V5"}
		for _, rejected := range []struct {
			transport, endpoint string
			keys                any
		}{
			{"webpush", " ", keys},
			{"webpush", "http://push.example.test/device", keys},
			{"webpush", "https://push.example.test/device", map[string]any{"auth": keys.Auth}},
			{"apns", "fixture-native-token", keys},
			{"unknown", "fixture-native-token", nil},
		} {
			args := map[string]any{"transport": rejected.transport, "endpoint": rejected.endpoint, "keys": rejected.keys}
			response := f.request(t, owner, subscribePushMutation, args)
			require.Len(t, response.Errors, 1)
			require.Equal(t, "VALIDATION", response.Errors[0].Extensions.Code)
		}
		anonymous := f.request(t, uuid.Nil, subscribePushMutation, map[string]any{
			"transport": "webpush", "endpoint": "https://push.example.test/device", "keys": keys,
		})
		require.Len(t, anonymous.Errors, 1)
		require.Equal(t, "FORBIDDEN", anonymous.Errors[0].Extensions.Code)
		require.Empty(t, f.devices(t, owner))
		var first, newest model.PushSubscription
		for i := range 11 {
			newest = f.subscribe(t, owner, "webpush", fmt.Sprintf("https://push.example.test/device/%d", i), keys)
			if i == 0 {
				first = newest
			}
		}
		devices := f.devices(t, owner)
		require.Len(t, devices, 10)
		for _, device := range devices {
			require.NotEqual(t, first.ID, device.ID)
		}
		args := map[string]any{"id": newest.ID}
		denied := f.request(t, other, disablePushMutation, args)
		require.Len(t, denied.Errors, 1)
		require.Equal(t, "NOT_FOUND", denied.Errors[0].Extensions.Code)
		var changed bool
		f.request(t, owner, disablePushMutation, args).read(t, "unsubscribePush", &changed)
		require.True(t, changed)
		refreshed := f.subscribe(t, owner, "webpush", "https://push.example.test/device/10", keys)
		require.Equal(t, newest.ID, refreshed.ID)
		require.Equal(t, "disabled", refreshed.Status)
		rebound := f.subscribe(t, other, "webpush", "https://push.example.test/device/10", keys)
		require.Equal(t, newest.ID, rebound.ID)
		require.Equal(t, "disabled", rebound.Status)
		f.request(t, other, enablePushMutation, args).read(t, "enablePush", &changed)
		require.True(t, changed)
		require.Len(t, f.devices(t, owner), 9)
		require.Len(t, f.devices(t, other), 1)
		require.Equal(t, "active", f.devices(t, other)[0].Status)
		f.request(t, other, enablePushMutation, args).read(t, "enablePush", &changed)
		require.True(t, changed)
		_, err := f.pool.Exec(t.Context(), "UPDATE push_subscription SET status='expired' WHERE id=$1", newest.ID)
		require.NoError(t, err)
		expired := f.request(t, other, enablePushMutation, args)
		require.Len(t, expired.Errors, 1)
		require.Equal(t, "VALIDATION", expired.Errors[0].Extensions.Code)
		require.Equal(t, "active", f.subscribe(t, other, "webpush", "https://push.example.test/device/10", keys).Status)
		wrongClass := f.request(t, other, subscribePushMutation, map[string]any{
			"transport": "apns", "endpoint": "https://push.example.test/device/10",
		})
		require.Len(t, wrongClass.Errors, 1)
		require.Equal(t, "CONFLICT", wrongClass.Errors[0].Extensions.Code)
		private := f.request(t, owner, `{viewer{pushSubscriptions{endpoint}}}`, nil)
		require.Len(t, private.Errors, 1)
		require.Equal(t, "VALIDATION", private.Errors[0].Extensions.Code)
	})

	t.Run("Native", func(t *testing.T) {
		f := newNotificationHTTPFixture(t)
		owner := f.user(t)
		keys := app.WebPushKeys{Auth: "dGVzdC1hdXRo", P256DH: "dGVzdC1wdWJsaWMta2V5"}
		browser := f.subscribe(t, owner, "webpush", "https://push.example.test/browser", keys)
		var first, newest model.PushSubscription
		for i := range 11 {
			transport := []string{"fcm", "apns"}[i%2]
			newest = f.subscribe(t, owner, transport, fmt.Sprintf("native-token-%d", i), nil)
			if i == 0 {
				first = newest
			}
		}
		devices := f.devices(t, owner)
		require.Len(t, devices, 11)
		require.Contains(t, devices, browser)
		for _, device := range devices {
			require.NotEqual(t, first.ID, device.ID)
		}
		args := map[string]any{"id": newest.ID}
		noNativeEnable := f.request(t, owner, enablePushMutation, args)
		require.Len(t, noNativeEnable.Errors, 1)
		require.Equal(t, "VALIDATION", noNativeEnable.Errors[0].Extensions.Code)
		anonymous := f.request(t, uuid.Nil, disablePushMutation, args)
		require.Len(t, anonymous.Errors, 1)
		require.Equal(t, "FORBIDDEN", anonymous.Errors[0].Extensions.Code)
		var changed bool
		f.request(t, owner, disablePushMutation, map[string]any{"id": newest.ID}).read(t, "unsubscribePush", &changed)
		require.True(t, changed)
		require.Len(t, f.devices(t, owner), 10)
		registered := f.subscribe(t, owner, "fcm", "native-token-10", nil)
		require.NotEqual(t, newest.ID, registered.ID)
		require.Equal(t, "active", registered.Status)
	})
}
