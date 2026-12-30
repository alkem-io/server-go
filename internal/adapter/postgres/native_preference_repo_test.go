package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativePreferencesAreLatestAndPrivateToActorAndDevice(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	_, member, outsider := modelRoom(t, pool)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := func(actor uuid.UUID, device string) context.Context {
		acting := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
		return app.WithMessageIdentity(acting, app.MessageIdentity{
			Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: device,
		})
	}
	first, second := uuid.NewString(), uuid.NewString()
	owner := ctx(member, first)
	const notifications = "device_notifications"
	const settings = "web_settings"
	declarations := map[string]struct {
		schema string
		keyed  bool
	}{
		notifications: {`{"type":"object","required":["is_silenced"],"properties":{"is_silenced":{"type":"boolean"}},"additionalProperties":false}`, true},
		settings:      {`{"type":"object"}`, false},
	}
	rawSchemas := make(map[string][]byte, len(declarations))
	for name, declaration := range declarations {
		rawSchemas["native/"+name] = []byte(declaration.schema)
	}
	schemas, err := kind.CompileSchemas(rawSchemas)
	require.NoError(t, err)
	store.SetRegistry(RegistryData{Schemas: schemas})
	for name, declaration := range declarations {
		_, err := pool.Exec(t.Context(), `INSERT INTO attribute_type(namespace,name,kind,value_schema,options)
			VALUES('native',$1,'actor_state',$2::jsonb,jsonb_build_object('internal',true,'self_keyed',true,'keyed',$3::boolean))
			ON CONFLICT(namespace,name) DO UPDATE SET kind=EXCLUDED.kind,value_schema=EXCLUDED.value_schema,options=EXCLUDED.options`,
			name, declaration.schema, declaration.keyed)
		require.NoError(t, err)
	}
	var messageCount int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM message WHERE scope_id = $1", member).Scan(&messageCount))
	require.NoError(t, store.SetMatrixPreference(owner, settings, json.RawMessage(`{"revision":1}`)))
	require.NoError(t, store.SetMatrixPreference(owner, settings, json.RawMessage(`{"revision":2}`)))
	require.NoError(t, store.SetMatrixPreference(owner, notifications, json.RawMessage(`{"is_silenced":true}`)))
	require.ErrorIs(t, store.SetMatrixPreference(owner, notifications, json.RawMessage(`{"is_silenced":"yes"}`)), domain.ErrInvalid)
	require.ErrorIs(t, store.SetMatrixPreference(owner, "direct", json.RawMessage(`{}`)), domain.ErrNotFound)
	unverified := app.WithActor(t.Context(), app.ActorContext{Requester: member, Effective: member})
	require.ErrorIs(t, store.SetMatrixPreference(unverified, settings, json.RawMessage(`{}`)), domain.ErrForbidden)
	hidden, err := store.ReadMatrixPreferences(unverified)
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Empty(t, hidden, "the owner without a verified Matrix device receives no data")
	var after int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM message WHERE scope_id = $1", member).Scan(&after))
	assert.Equal(t, messageCount, after, "preferences never write message rows")

	prefs, err := store.ReadMatrixPreferences(owner)
	require.NoError(t, err)
	require.Len(t, prefs, 2)
	assert.JSONEq(t, `{"revision":2}`, string(prefs[settings]))
	assert.JSONEq(t, `{"is_silenced":true}`, string(prefs[notifications]))
	otherDevice, err := store.ReadMatrixPreferences(ctx(member, second))
	require.NoError(t, err)
	require.Len(t, otherDevice, 1)
	assert.JSONEq(t, `{"revision":2}`, string(otherDevice[settings]))
	noPrefs, err := store.ReadMatrixPreferences(ctx(outsider, first))
	require.NoError(t, err)
	assert.Empty(t, noPrefs)

	sync, err := store.ReadConversationSync(owner, app.ConversationSyncRead{Preferences: true, ConversationRooms: []uuid.UUID{}})
	require.NoError(t, err)
	assert.Equal(t, prefs, sync.Preferences)

	_, err = pool.Exec(t.Context(), `DELETE FROM attribute_type WHERE namespace='native' AND name='breadcrumbs'`)
	require.NoError(t, err)
	require.ErrorIs(t, store.SetMatrixPreference(owner, "breadcrumbs", json.RawMessage(`{"recent_rooms":[]}`)), domain.ErrKindUnbound)

	err = store.WithReadTransaction(owner, func(ctx context.Context, bound *BoundStore) error {
		_, err := bound.db.Exec(ctx, `SELECT 1/0`)
		require.Error(t, err)
		values, err := bound.ReadMatrixPreferences(ctx)
		require.ErrorContains(t, err, "read matrix preferences")
		require.Empty(t, values)
		return err
	})
	require.Error(t, err, "an interrupted preference read cannot return any settings")

	err = source.Write(owner, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
		_, err := view.Exec(ctx, `SELECT 1/0`)
		require.Error(t, err)
		return store.BindView(view).SetMatrixPreference(ctx, settings, json.RawMessage(`{"revision":3}`))
	})
	require.Error(t, err, "an interrupted preference binding cannot write")
	retained, err := store.ReadMatrixPreferences(owner)
	require.NoError(t, err)
	assert.Equal(t, prefs, retained)
}
