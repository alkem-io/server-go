package postgres

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixSyncDeliveryHonorsStoredBrowserExpiry(t *testing.T) {
	t.Parallel()
	pool, store, purpose := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	coreCtx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	now := time.Now()
	browserValue := func(at time.Time) []byte {
		return []byte(fmt.Sprintf(`{"protocol":"classic","device":"test-device","client_conn_id":"","rooms":[],"expires_at_unix":%d}`, at.Unix()))
	}
	oldButLive, earlyExpiry, stock := uuid.New(), uuid.New(), uuid.New()
	active := browserValue(now.Add(72 * time.Hour))
	expired := browserValue(now.Add(-time.Hour))
	for _, entry := range []struct {
		key   uuid.UUID
		value []byte
	}{
		{oldButLive, active}, {earlyExpiry, expired}, {stock, []byte(matrixDeliveryInitial)},
	} {
		saved, err := store.SaveMatrixDelivery(ownerCtx, entry.key, uuid.Nil, nil, entry.value)
		require.NoError(t, err)
		require.True(t, saved)
	}
	_, err = pool.Exec(t.Context(), `UPDATE entity_actor_attribute SET updated_at=now()-interval '4 days'
WHERE entity_id=$1 AND actor_id=$1 AND attribute_type_id=$2 AND state_key=ANY($3::text[])`,
		owner, purpose, []string{oldButLive.String(), stock.String()})
	require.NoError(t, err)
	stored, _, err := store.ReadMatrixDelivery(ownerCtx, oldButLive)
	require.NoError(t, err)
	require.JSONEq(t, string(active), string(stored))
	stored, _, err = store.ReadMatrixDelivery(ownerCtx, earlyExpiry)
	require.NoError(t, err)
	require.Nil(t, stored, "the browser deadline expires even a recently written row")
	saved, err := store.SaveMatrixDelivery(ownerCtx, earlyExpiry, uuid.Nil, expired, active)
	require.NoError(t, err)
	require.False(t, saved, "a stale poll cannot extend an expired cursor")
	deleted, err := store.SweepMatrixDelivery(coreCtx)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleted)
	var remaining int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM entity_actor_attribute
WHERE entity_id=$1 AND actor_id=$1 AND attribute_type_id=$2`, owner, purpose).Scan(&remaining))
	require.Equal(t, 1, remaining)
}

const matrixDeliveryInitial = `{"protocol":"classic","device":"test-device","client_conn_id":"","rooms":[]}`

func TestMatrixSyncDeliveryCAS(t *testing.T) {
	t.Parallel()
	pool, store, purpose := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	other, _ := modelUser(t, pool)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	otherCtx := app.WithActor(t.Context(), app.ActorContext{Requester: other, Effective: other})
	key := uuid.New()
	first := []byte(matrixDeliveryInitial)
	second := []byte(`{"protocol":"classic","device":"test-device","client_conn_id":"","rooms":[{"id":"` + uuid.New().String() + `","keys":[]}]}`)

	read, _, err := store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	require.Nil(t, read)
	saved, err := store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, first, second)
	require.NoError(t, err)
	require.False(t, saved, "an old cursor cannot recreate missing delivery state")
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, first)
	require.NoError(t, err)
	require.True(t, saved)
	current, refreshAt, err := store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, current, nil)
	require.NoError(t, err)
	require.True(t, saved)
	retained, nextRefresh, err := store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	require.Equal(t, current, retained)
	require.True(t, nextRefresh.After(refreshAt))
	read, _, err = store.ReadMatrixDelivery(otherCtx, key)
	require.NoError(t, err)
	require.Nil(t, read, "a delivery key is scoped to its actor")
	saved, err = store.SaveMatrixDelivery(otherCtx, key, uuid.Nil, first, second)
	require.NoError(t, err)
	require.False(t, saved)
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, second)
	require.NoError(t, err)
	require.False(t, saved, "an initial sync cannot overwrite a live cursor")

	type result struct {
		saved bool
		err   error
	}
	start := make(chan struct{})
	replies := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			saved, err := store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, first, second)
			replies <- result{saved, err}
		}()
	}
	close(start)
	a, b := <-replies, <-replies
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.NotEqual(t, a.saved, b.saved, "only one sync may advance the same cursor")
	read, _, err = store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	assert.JSONEq(t, string(second), string(read))

	_, err = pool.Exec(t.Context(), `UPDATE entity_actor_attribute SET updated_at=now()-interval '4 days'
WHERE entity_id=$1 AND actor_id=$1 AND attribute_type_id=$2 AND state_key=$3::uuid::text`, owner, purpose, key)
	require.NoError(t, err)
	read, _, err = store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	require.Nil(t, read)
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, second, first)
	require.NoError(t, err)
	require.False(t, saved, "an expired cursor cannot be advanced")
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, first)
	require.NoError(t, err)
	require.True(t, saved, "an initial sync takes over its expired key, as a sync stream's fixed key needs (#22)")
	read, _, err = store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	assert.JSONEq(t, string(first), string(read))
}

// An ended sync stream's release (#22) removes only its own claim: another generation's record, and another actor's,
// stay as they are, and the released record keeps its cursor, presence and expiry.
func TestMatrixSyncDeliveryReleasesOnlyItsStream(t *testing.T) {
	t.Parallel()
	pool, store, _ := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	other, _ := modelUser(t, pool)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	otherCtx := app.WithActor(t.Context(), app.ActorContext{Requester: other, Effective: other})
	key, stream := uuid.New(), uuid.New()
	cursor := `"protocol":"sliding","device":"test-device","client_conn_id":"tab","rooms":[],"epoch":"` + uuid.NewString() + `",
"expires_at_unix":` + fmt.Sprint(time.Now().Add(time.Hour).Unix()) + `,"presence":"online"`
	claimed := `{` + cursor + `,"stream":"` + stream.String() + `","selection":{"lists":{},"room_subscriptions":{}}}`
	saved, err := store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, []byte(claimed))
	require.NoError(t, err)
	require.True(t, saved)
	read := func() string {
		value, _, err := store.ReadMatrixDelivery(ownerCtx, key)
		require.NoError(t, err)
		return string(value)
	}

	require.NoError(t, store.ReleaseMatrixDeliveryStream(ownerCtx, key, uuid.New()))
	require.NoError(t, store.ReleaseMatrixDeliveryStream(otherCtx, key, stream))
	require.JSONEq(t, claimed, read(), "another stream's release and another actor's leave the claim")
	require.NoError(t, store.ReleaseMatrixDeliveryStream(ownerCtx, key, stream))
	require.JSONEq(t, `{`+cursor+`}`, read(), "the release removes only the stream and its selection")

	// An expired record stays expired: a release does not make its position live again.
	expired, expiredStream := uuid.New(), uuid.New()
	saved, err = store.SaveMatrixDelivery(ownerCtx, expired, uuid.Nil, nil,
		[]byte(`{`+cursor+`,"stream":"`+expiredStream.String()+`"}`))
	require.NoError(t, err)
	require.True(t, saved)
	_, err = pool.Exec(t.Context(), `UPDATE entity_actor_attribute SET updated_at=now()-interval '400 days'
WHERE entity_id=$1 AND actor_id=$1 AND state_key=$2::uuid::text`, owner, expired)
	require.NoError(t, err)
	require.NoError(t, store.ReleaseMatrixDeliveryStream(ownerCtx, expired, expiredStream))
	value, _, err := store.ReadMatrixDelivery(ownerCtx, expired)
	require.NoError(t, err)
	require.Nil(t, value, "the expired record is not revived")
}

func TestMatrixSyncDeliverySweepUsesDeviceIdleAndKeepsOtherState(t *testing.T) {
	t.Parallel()
	deployment := config.DefaultCorePolicy()
	deployment.Matrix.Session.DeviceIdle = time.Minute
	pool, store, purpose := matrixDeliveryFixture(t, deployment)
	owner, _ := modelUser(t, pool)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	coreCtx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})

	value := []byte(matrixDeliveryInitial)
	expired, current := uuid.New(), uuid.New()
	_, err = pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute (entity_id,actor_id,attribute_type_id,state_key,value,updated_at)
SELECT $1::uuid,$1,$2::uuid,gen_random_uuid()::text,$3::jsonb,now()-interval '2 minutes' FROM generate_series(1,256)
UNION ALL SELECT $1,$1,$2,$4::uuid::text,$3,now()-interval '2 minutes'
UNION ALL SELECT $1,$1,$2,$5::uuid::text,$3,now()`, owner, purpose, value, expired, current)
	require.NoError(t, err)
	preferences := app.WithMessageIdentity(ownerCtx, app.MessageIdentity{
		Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: uuid.NewString(),
	})
	_, err = pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute (entity_id,actor_id,attribute_type_id,state_key,value,updated_at)
SELECT $1,$1,id,'','{"theme":"dark"}',now()-interval '2 minutes' FROM attribute_type
WHERE kind='actor_state' AND namespace='native' AND name='web_settings'`, owner)
	require.NoError(t, err)

	read, _, err := store.ReadMatrixDelivery(ownerCtx, expired)
	require.NoError(t, err)
	require.Nil(t, read, "a shortened configured lifetime also hides expired reads")
	deleted, err := store.SweepMatrixDelivery(ownerCtx)
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Zero(t, deleted)
	deleted, err = store.SweepMatrixDelivery(coreCtx)
	require.NoError(t, err)
	require.EqualValues(t, 256, deleted)
	deleted, err = store.SweepMatrixDelivery(coreCtx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	read, _, err = store.ReadMatrixDelivery(ownerCtx, current)
	require.NoError(t, err)
	assert.JSONEq(t, string(value), string(read))
	remaining, err := store.ReadMatrixPreferences(preferences)
	require.NoError(t, err)
	assert.JSONEq(t, `{"theme":"dark"}`, string(remaining["web_settings"]))

	tx := beginFixtureView(t, coreCtx, pool)
	t.Cleanup(func() { _ = tx.Rollback(coreCtx) })
	_, err = tx.Exec(coreCtx, `UPDATE agent SET status='disabled' WHERE id=$1`, core)
	require.NoError(t, err)
	deleted, err = store.BindView(tx.View).SweepMatrixDelivery(coreCtx)
	require.ErrorIs(t, err, domain.ErrInvalid, "a disabled service may not sweep other actors' state")
	require.Zero(t, deleted)
}

func TestMatrixSyncDeliveryRefusesMissingPurpose(t *testing.T) {
	t.Parallel()
	pool, store, purpose := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	owner, _ := modelUser(t, pool)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	key := uuid.New()
	_, err := pool.Exec(t.Context(), `DELETE FROM attribute_type WHERE id=$1`, purpose)
	require.NoError(t, err)
	read, _, err := store.ReadMatrixDelivery(ownerCtx, key)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.Nil(t, read)
	saved, err := store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, []byte(matrixDeliveryInitial))
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.False(t, saved)
}

func matrixDeliveryFixture(t *testing.T, deployment config.CorePolicy) (*pgxpool.Pool, *Store, uuid.UUID) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO attribute_type(namespace,name,kind,value_schema,options)
VALUES('native','sync_delivery','actor_state','{"type":"object"}','{"internal":true,"self_keyed":true,"keyed":true}')
ON CONFLICT(namespace,name) DO NOTHING`)
	require.NoError(t, err)
	var purpose uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT id FROM attribute_type WHERE namespace='native' AND name='sync_delivery'`).Scan(&purpose))
	return pool, NewStore(pgscope.New(pool), deployment), purpose
}

// A presence PUT on the same device rewrites only the presence mode of the device's delivery, so a sync that read
// the delivery before it still saves its response; a change to what was delivered still supersedes it, and the
// presence PUT in turn is not superseded by a sync that changed only the presence mode.
func TestMatrixSyncDeliveryIgnoresConcurrentPresenceMode(t *testing.T) {
	pool, _, _ := matrixDeliveryFixture(t, config.DefaultCorePolicy())
	store := registeredStore(t, pgscope.New(pool))
	owner, _ := modelUser(t, pool)
	ownerCtx := app.WithMessageIdentity(app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner}),
		app.MessageIdentity{DeviceID: "test-device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
	key := uuid.New()
	online := []byte(`{"protocol":"classic","device":"test-device","client_conn_id":"","rooms":[],"presence":"online"}`)
	saved, err := store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, nil, online)
	require.NoError(t, err)
	require.True(t, saved)

	read, _, err := store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	require.NoError(t, store.SetMatrixPresence(ownerCtx, "unavailable", "Away", time.Minute))
	next := []byte(`{"protocol":"classic","device":"test-device","client_conn_id":"","rooms":[{"id":"` + uuid.New().String() + `","keys":[]}],"presence":"online"}`)
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, read, next)
	require.NoError(t, err)
	require.True(t, saved, "a presence PUT does not supersede the sync that was waiting")

	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, read, online)
	require.NoError(t, err)
	require.False(t, saved, "a newer delivered response still supersedes an older sync")

	read, _, err = store.ReadMatrixDelivery(ownerCtx, key)
	require.NoError(t, err)
	var stored map[string]any
	require.NoError(t, json.Unmarshal(read, &stored))
	stored["presence"] = "unavailable"
	idle, err := json.Marshal(stored)
	require.NoError(t, err)
	saved, err = store.SaveMatrixDelivery(ownerCtx, key, uuid.Nil, read, idle)
	require.NoError(t, err)
	require.True(t, saved)
	require.NoError(t, store.SetMatrixPresence(ownerCtx, "online", "Back", time.Minute),
		"a sync that changed only the presence mode does not supersede a presence PUT")
}
