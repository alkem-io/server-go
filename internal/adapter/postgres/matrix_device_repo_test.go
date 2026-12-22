package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The writer selects the exact family; the declared lifecycle guard admits every change.
func TestMatrixDeviceGrantWritesSelectTheFamilyAndTheGuardAdmitsTheLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testkit.RegistryDatabase(t)
	s := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	s.SetRegistry(registry)
	devices := s.DeviceGrants()

	// Users are parked, never deleted, and the guard refuses deleting a device row: this actor stays.
	actor, _ := modelUser(t, pool)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: uuid.New()},
		RequesterID: actor, EffectiveID: actor, Subject: uuid.New(), DeviceID: "DEVICE1"}

	state, err := devices.ClaimDeviceGrant(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantClaiming, state)
	got, err := devices.DeviceGrant(ctx, actor, "DEVICE1")
	require.NoError(t, err)
	want := grant
	want.State = app.DeviceGrantClaiming
	require.Equal(t, want, *got, "the row is the bound family")
	state, err = devices.ClaimDeviceGrant(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantClaiming, state, "the same family claimed again is unchanged")

	foreign := grant
	foreign.ConsentRequestID = uuid.New()
	_, err = devices.ClaimDeviceGrant(ctx, foreign)
	require.ErrorIs(t, err, domain.ErrConflict, "a device bound to one family refuses another")
	require.ErrorIs(t, devices.PromoteDeviceGrant(ctx, foreign), domain.ErrConflict, "a wrong-family promote is refused")
	for name, bend := range map[string]func(*app.DeviceGrant){
		"another requester":        func(g *app.DeviceGrant) { g.RequesterID = uuid.New() },
		"another provider subject": func(g *app.DeviceGrant) { g.Subject = uuid.New() },
		"another client":           func(g *app.DeviceGrant) { g.ClientID = "element-x-android" },
	} {
		replay := grant
		bend(&replay)
		_, err = devices.ClaimDeviceGrant(ctx, replay)
		require.ErrorIs(t, err, domain.ErrConflict, "a replay of this family under %s is not this family", name)
	}

	stored := func() string {
		var value string
		require.NoError(t, pool.QueryRow(ctx, `SELECT a.value::text FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
			WHERE t.namespace='core' AND t.name='matrix_device' AND a.entity_id=$1 AND a.state_key='DEVICE1'`, actor).Scan(&value))
		return value
	}
	var promotions errgroup.Group
	for range 2 {
		promotions.Go(func() error { return devices.PromoteDeviceGrant(ctx, grant) })
	}
	require.NoError(t, promotions.Wait())
	require.NoError(t, devices.PromoteDeviceGrant(ctx, grant), "promoting a live family again is a no-op")
	live := stored()
	state, err = devices.ClaimDeviceGrant(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantLive, state, "a replayed claim never rewinds a live family")
	require.Equal(t, live, stored(), "and preserves the existing value, bound_at included")

	unrecordable := app.WithActor(ctx, app.ActorContext{Requester: uuid.New(), Effective: actor})
	require.Error(t, devices.MarkDeviceGrantRevoked(unrecordable, grant), "the audit initiator must exist")
	require.Equal(t, live, stored(), "the failed audit rolls back the grant transition")

	delegate, _ := modelUser(t, pool)
	delegated := app.WithActor(ctx, app.ActorContext{Requester: delegate, Effective: actor})
	require.NoError(t, devices.MarkDeviceGrantRevoked(delegated, grant))
	require.NoError(t, devices.MarkDeviceGrantRevoked(ctx, grant), "a repeated revoke is a no-op")
	err = devices.PromoteDeviceGrant(ctx, grant)
	require.ErrorIs(t, err, domain.ErrInvalid, "revoked is terminal")
	require.ErrorContains(t, err, "transition is not declared", "refused by the SQL lifecycle guard; the writer filters no state")
	got, err = devices.DeviceGrant(ctx, actor, "DEVICE1")
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantRevoked, got.State)
	revoked := stored()
	state, err = devices.ClaimDeviceGrant(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantRevoked, state, "a replayed claim reports the terminal state; a fresh sign-in needs a fresh device")
	require.Equal(t, revoked, stored(), "and preserves the existing value, bound_at included")

	assertAudit := func(outcome string, initiator uuid.UUID, device string) {
		t.Helper()
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='matrix_session'
			AND action='device_grant' AND outcome=$1 AND subject_id=$2 AND initiator_id=$3 AND effective_actor_id=$2
			AND initiator_role='self' AND payload=$4::jsonb`, outcome, actor, initiator, `{"device_id":"`+device+`"}`).Scan(&count))
		require.Equal(t, 1, count, outcome)
	}
	assertAudit("key_minted", actor, "DEVICE1")
	assertAudit("key_revoked", delegate, "DEVICE1")
	stale := grant
	stale.DeviceID, stale.ConsentRequestID = "STALE", uuid.New()
	_, err = devices.ClaimDeviceGrant(ctx, stale)
	require.NoError(t, err)
	require.NoError(t, devices.MarkDeviceGrantRevoked(context.Background(), stale))
	assertAudit("key_revoked", actor, "STALE")
	var audits int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
		WHERE category='matrix_session' AND action='device_grant' AND subject_id=$1`, actor).Scan(&audits))
	require.Equal(t, 3, audits, "only the live and revoked transitions write audits")

	_, err = devices.DeviceGrant(ctx, actor, "UNKNOWN")
	require.ErrorIs(t, err, domain.ErrNotFound)
	pool.Close()
	_, err = devices.ClaimDeviceGrant(ctx, grant)
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrConflict, "a failed write is not a foreign family")
}

func TestMatrixDeviceGrantReadsRefuseMalformedDurableIdentity(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	ctx := f.context(t.Context())
	subject, family := uuid.New(), uuid.New()
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,'malformed-grant',jsonb_build_object('requester','not-a-uuid','provider_subject',$2::uuid,
 'consent_request_id',$3::uuid,'client_id','element','state','claiming','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`, f.actor, subject, family)
	require.NoError(t, err)
	row, err := f.store.DeviceGrants().DeviceGrant(ctx, f.actor, "malformed-grant")
	require.Error(t, err)
	require.Nil(t, row)
	rows, err := f.store.DeviceGrants().ClaimingDeviceGrants(ctx, subject, "element")
	require.Error(t, err, "reconciliation must refuse an undecodable family before provider revocation")
	require.Nil(t, rows)
}
