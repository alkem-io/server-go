package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	store   *postgres.Store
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
		Notifications: &app.NotificationService{Repo: store.Notifications(), PushApp: func(id string) string { return map[string]string{"messenger.ios": "apns"}[id] }},
		Settings:      &app.SettingsService{Tx: store},
		Viewer:        &app.ViewerService{Reader: store, Accounts: store},
		Boot:          &app.BootService{Reader: reader, Repository: store},
		Subtree:       reader,
	}
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	})
	return notificationHTTPFixture{pool: pool, store: store, handler: graphadapter.NewServer(executable, false, false)}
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
	return f.requestAs(t, app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == uuid.Nil}, query, variables)
}

func (f notificationHTTPFixture) requestAs(t *testing.T, actor app.ActorContext, query string, variables map[string]any) notificationGraphResponse {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), actor)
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
	t.Parallel()
	// The RFC 8291 example receiver's public subscription keys.
	keys := app.WebPushKeys{
		Auth:   "BTBZMqHH6r4Tts7J_aSIgg",
		P256DH: "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
	}
	t.Run("Browser", func(t *testing.T) {
		f := newNotificationHTTPFixture(t)
		owner, other := f.user(t), f.user(t)
		for _, rejected := range []struct {
			name, transport, endpoint string
			keys                      any
		}{
			{"missing endpoint", "webpush", " ", keys},
			{"insecure endpoint", "webpush", "http://push.example.test/device", keys},
			{"missing public key", "webpush", "https://push.example.test/device", map[string]any{"auth": keys.Auth}},
			{"oversized keys", "webpush", "https://push.example.test/device",
				app.WebPushKeys{Auth: strings.Repeat("A", 500), P256DH: strings.Repeat("A", 500)}},
			{"short public key", "webpush", "https://push.example.test/device", app.WebPushKeys{Auth: keys.Auth, P256DH: keys.Auth}},
			{"long auth secret", "webpush", "https://push.example.test/device", app.WebPushKeys{Auth: keys.P256DH, P256DH: keys.P256DH}},
			{"malformed public key", "webpush", "https://push.example.test/device",
				app.WebPushKeys{Auth: keys.Auth, P256DH: "+" + keys.P256DH[1:]}},
			{"malformed auth secret", "webpush", "https://push.example.test/device",
				app.WebPushKeys{Auth: "!" + keys.Auth[1:], P256DH: keys.P256DH}},
			{"native transport with browser keys", "apns", "fixture-native-token", keys},
			{"unknown transport", "unknown", "fixture-native-token", nil},
		} {
			t.Run(rejected.name, func(t *testing.T) {
				args := map[string]any{"transport": rejected.transport, "endpoint": rejected.endpoint, "keys": rejected.keys}
				response := f.request(t, owner, subscribePushMutation, args)
				require.Len(t, response.Errors, 1)
				require.Equal(t, "VALIDATION", response.Errors[0].Extensions.Code)
			})
		}
		anonymous := f.request(t, uuid.Nil, subscribePushMutation, map[string]any{
			"transport": "webpush", "endpoint": "https://push.example.test/device", "keys": keys,
		})
		require.Len(t, anonymous.Errors, 1)
		require.Equal(t, "FORBIDDEN", anonymous.Errors[0].Extensions.Code)
		require.Empty(t, f.devices(t, owner))
		// A person keeps 20 push devices per class, the oldest going first (the user's decision of 2026-12-30, #450).
		var first, newest model.PushSubscription
		for i := range 21 {
			newest = f.subscribe(t, owner, "webpush", fmt.Sprintf("https://push.example.test/device/%d", i), keys)
			if i == 0 {
				first = newest
			}
			if i == 19 {
				require.Len(t, f.devices(t, owner), 20, "20 devices all stay")
				require.Contains(t, f.devices(t, owner), first)
			}
		}
		devices := f.devices(t, owner)
		require.Len(t, devices, 20, "the 21st replaces the oldest")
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
		padded := app.WebPushKeys{Auth: keys.Auth + "==", P256DH: keys.P256DH + "="}
		refreshed := f.subscribe(t, owner, "webpush", "https://push.example.test/device/20", padded)
		require.Equal(t, newest.ID, refreshed.ID)
		require.Equal(t, "disabled", refreshed.Status)
		rebound := f.subscribe(t, other, "webpush", "https://push.example.test/device/20", keys)
		require.Equal(t, newest.ID, rebound.ID)
		require.Equal(t, "disabled", rebound.Status)
		f.request(t, other, enablePushMutation, args).read(t, "enablePush", &changed)
		require.True(t, changed)
		require.Len(t, f.devices(t, owner), 19)
		require.Len(t, f.devices(t, other), 1)
		require.Equal(t, "active", f.devices(t, other)[0].Status)
		f.request(t, other, enablePushMutation, args).read(t, "enablePush", &changed)
		require.True(t, changed)
		_, err := f.pool.Exec(t.Context(), "UPDATE push_subscription SET status='expired' WHERE id=$1", newest.ID)
		require.NoError(t, err)
		expired := f.request(t, other, enablePushMutation, args)
		require.Len(t, expired.Errors, 1)
		require.Equal(t, "VALIDATION", expired.Errors[0].Extensions.Code)
		require.Equal(t, "active", f.subscribe(t, other, "webpush", "https://push.example.test/device/20", keys).Status)
		wrongClass := f.request(t, other, subscribePushMutation, map[string]any{
			"transport": "apns", "endpoint": "https://push.example.test/device/20",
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
		browser := f.subscribe(t, owner, "webpush", "https://push.example.test/browser", keys)
		var first, newest model.PushSubscription
		for i := range 21 {
			transport := []string{"fcm", "apns"}[i%2]
			newest = f.subscribe(t, owner, transport, fmt.Sprintf("native-token-%d", i), nil)
			if i == 0 {
				first = newest
			}
			if i == 19 {
				require.Len(t, f.devices(t, owner), 21, "20 native devices and the browser all stay")
				require.Contains(t, f.devices(t, owner), first)
			}
		}
		devices := f.devices(t, owner)
		require.Len(t, devices, 21, "the 21st native device replaces the oldest; the browser keeps its own 20")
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
		require.Len(t, f.devices(t, owner), 20)
		registered := f.subscribe(t, owner, "fcm", "native-token-20", nil)
		require.NotEqual(t, newest.ID, registered.ID)
		require.Equal(t, "active", registered.Status)
	})

	// A registration whose device logged out before it committed holds no slot: it evicts none of the 20 live ones (#270).
	t.Run("Dead", func(t *testing.T) {
		f := newNotificationHTTPFixture(t)
		owner := f.user(t)
		for i := range 20 {
			f.subscribe(t, owner, "fcm", fmt.Sprintf("live-token-%d", i), nil)
		}
		var dead uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at,device_id)
SELECT $1,id,'dead-token','active',now(),'LOGGED-OUT' FROM attribute_type WHERE namespace='push' AND kind='setting' AND name='transport.fcm'
RETURNING id`, owner).Scan(&dead))
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
		require.NoError(t, f.store.Notifications().WithNotificationWrite(ctx, func(ctx context.Context, tx app.NotificationWriteTx) error {
			transport, err := tx.FindPushTransport(ctx, "fcm")
			if err != nil {
				return err
			}
			return tx.TrimPush(ctx, owner, dead, transport)
		}))
		var live int
		var kept bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE endpoint LIKE 'live-token-%'), bool_or(id=$2)
FROM push_subscription WHERE user_id=$1`, owner, dead).Scan(&live, &kept))
		require.Equal(t, 20, live, "no live registration is evicted")
		require.False(t, kept, "the dead one goes over the cap")
	})
}

// TestNotificationPushAppsAndDeviceBindingOverHTTP: an app id names a configured app of the same transport (#264); a
// device-bound caller registers for its own live device only and unsubscribes only its own device's row (#270).
func TestNotificationPushAppsAndDeviceBindingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner := f.user(t)
	const subscribe = `mutation($transport:String!,$endpoint:String!,$app:String) {
  subscribePush(transport:$transport,endpoint:$endpoint,app:$app){id transport status app}
}`
	stored := func(endpoint string) (count int, device *string) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*), max(device_id) FROM push_subscription WHERE user_id=$1 AND endpoint=$2`,
			owner, endpoint).Scan(&count, &device))
		return count, device
	}
	for _, rejected := range []struct{ transport, app string }{{"apns", "unknown.app"}, {"fcm", "messenger.ios"}} {
		response := f.request(t, owner, subscribe, map[string]any{"transport": rejected.transport, "endpoint": "app-token", "app": rejected.app})
		require.Len(t, response.Errors, 1, rejected)
		require.Equal(t, "VALIDATION", response.Errors[0].Extensions.Code, rejected)
	}
	count, _ := stored("app-token")
	require.Zero(t, count, "a refused app stores nothing")
	var registered model.PushSubscription
	f.request(t, owner, subscribe, map[string]any{"transport": "apns", "endpoint": "app-token", "app": "messenger.ios"}).read(t, "subscribePush", &registered)
	require.Equal(t, "messenger.ios", *registered.App)
	var listed struct{ PushSubscriptions []model.PushSubscription }
	f.request(t, owner, `{viewer{pushSubscriptions{id transport status app}}}`, nil).read(t, "viewer", &listed)
	require.Equal(t, []model.PushSubscription{registered}, listed.PushSubscriptions)

	devices := f.store.DeviceGrants()
	grantCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	grant := func(id string, state app.DeviceGrantState) app.MatrixDevice {
		g := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "alkemio-messenger", ConsentRequestID: uuid.New()},
			RequesterID: owner, EffectiveID: owner, Subject: owner, DeviceID: id}
		_, err := devices.ClaimDeviceGrant(grantCtx, g)
		require.NoError(t, err)
		require.NoError(t, devices.PromoteDeviceGrant(grantCtx, g))
		if state == app.DeviceGrantRevoked {
			require.NoError(t, devices.MarkDeviceGrantRevoked(grantCtx, g))
		}
		return app.MatrixDevice{ID: id, Family: g.ConsentRequestID}
	}
	phone, tablet, gone := grant("PHONE", app.DeviceGrantLive), grant("TABLET", app.DeviceGrantLive), grant("GONE", app.DeviceGrantRevoked)
	on := func(device *app.MatrixDevice) app.ActorContext {
		return app.ActorContext{Requester: owner, Effective: owner, Authentication: app.SessionInfo{Authenticated: true, Device: device}}
	}
	register := func(device *app.MatrixDevice, endpoint string) notificationGraphResponse {
		return f.requestAs(t, on(device), subscribe, map[string]any{"transport": "apns", "endpoint": endpoint, "app": "messenger.ios"})
	}
	for name, device := range map[string]*app.MatrixDevice{
		"revoked device": &gone,
		"another family": {ID: phone.ID, Family: uuid.New()},
		"unknown device": {ID: "NONE", Family: phone.Family},
	} {
		response := register(device, "refused-token")
		require.Len(t, response.Errors, 1, name)
		require.Equal(t, "FORBIDDEN", response.Errors[0].Extensions.Code, name)
	}
	count, _ = stored("refused-token")
	require.Zero(t, count, "a refused device stores nothing")
	var onPhone, onTablet, unbound model.PushSubscription
	register(&phone, "phone-token").read(t, "subscribePush", &onPhone)
	register(&tablet, "tablet-token").read(t, "subscribePush", &onTablet)
	register(nil, "cookie-token").read(t, "subscribePush", &unbound)
	_, device := stored("phone-token")
	require.Equal(t, "PHONE", *device)
	_, device = stored("cookie-token")
	require.Nil(t, device, "a session without a device binds none")

	unsubscribe := func(device *app.MatrixDevice, id uuid.UUID) notificationGraphResponse {
		return f.requestAs(t, on(device), disablePushMutation, map[string]any{"id": id})
	}
	denied := unsubscribe(&tablet, onPhone.ID)
	require.Len(t, denied.Errors, 1)
	require.Equal(t, "NOT_FOUND", denied.Errors[0].Extensions.Code, "another device's registration is not this device's to end")
	count, _ = stored("phone-token")
	require.Equal(t, 1, count)
	var changed bool
	unsubscribe(&phone, onPhone.ID).read(t, "unsubscribePush", &changed)
	require.True(t, changed)
	unsubscribe(nil, onTablet.ID).read(t, "unsubscribePush", &changed)
	require.True(t, changed, "a session without a device ends any of its actor's registrations")
	unsubscribe(nil, unbound.ID).read(t, "unsubscribePush", &changed)
	require.True(t, changed)
	f.request(t, owner, `{viewer{pushSubscriptions{id transport status app}}}`, nil).read(t, "viewer", &listed)
	require.Equal(t, []model.PushSubscription{registered}, listed.PushSubscriptions)
}
