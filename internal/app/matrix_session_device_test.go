package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

type matrixInstancesWitness struct {
	result   session.InstanceAdmission
	err      error
	max      int
	idle     time.Duration
	calls    int
	tabs     []uuid.UUID
	released []uuid.UUID
}

func (s *matrixInstancesWitness) AdmitInstance(_ context.Context, _ string, tab uuid.UUID, maxDevices int, idle time.Duration) (session.InstanceAdmission, error) {
	s.calls++
	s.tabs = append(s.tabs, tab)
	s.max, s.idle = maxDevices, idle
	return s.result, s.err
}

func (s *matrixInstancesWitness) ReleaseInstance(_ context.Context, _ string, instance uuid.UUID) error {
	s.released = append(s.released, instance)
	return s.err
}

func TestMatrixSessionDeviceReleasesOnlyForTheBoundActor(t *testing.T) {
	service, instances, resolved := matrixDeviceService()
	instance := uuid.New()
	require.ErrorIs(t, service.Release(t.Context(), resolved, instance), domain.ErrKindUnbound)
	require.Empty(t, instances.released)
	require.NoError(t, service.Release(WithActor(t.Context(), resolved.Actor), resolved, instance))
	require.Equal(t, []uuid.UUID{instance}, instances.released)
}

func matrixDeviceService() (*MatrixSessionDeviceService, *matrixInstancesWitness, SessionResolution) {
	instances := &matrixInstancesWitness{result: session.InstanceAdmitted}
	actor := uuid.New()
	resolved := SessionResolution{State: SessionValid, SessionID: uuid.NewString(), Actor: ActorContext{Requester: actor, Effective: actor}}
	return &MatrixSessionDeviceService{Policy: MatrixSessionPolicy{MaxDevices: 7, IdleWindow: 8 * time.Hour}, Instances: instances}, instances, resolved
}

func TestMatrixSessionDeviceSharesIdentityAndAdmitsEachTab(t *testing.T) {
	service, instances, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	first, second := uuid.New(), uuid.New()
	a, err := service.Admit(ctx, resolved, first)
	require.NoError(t, err)
	b, err := service.Admit(ctx, resolved, second)
	require.NoError(t, err)
	reloaded, err := service.Admit(ctx, resolved, first)
	require.NoError(t, err)
	require.Equal(t, a, reloaded)
	require.Equal(t, a, b)
	require.Equal(t, []uuid.UUID{first, second, first}, instances.tabs)
	namespace := uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")
	require.Equal(t, uuid.NewSHA1(namespace, []byte(resolved.SessionID)), a)
	require.Equal(t, 7, instances.max)
	require.Equal(t, 8*time.Hour, instances.idle)
	resolved.SessionID = uuid.NewString()
	otherSession, err := service.Admit(ctx, resolved, first)
	require.NoError(t, err)
	require.NotEqual(t, a, otherSession)
}

func TestMatrixSessionDeviceRefusesAFullOrUnavailableSession(t *testing.T) {
	for _, tc := range []struct {
		result session.InstanceAdmission
		err    error
		want   error
	}{
		{session.InstanceAtLimit, nil, ErrMatrixClientInstanceLimit},
		{session.InstanceAdmitted, domain.ErrNotFound, domain.ErrNotFound},
	} {
		service, instances, resolved := matrixDeviceService()
		instances.result, instances.err = tc.result, tc.err
		device, err := service.Admit(WithActor(t.Context(), resolved.Actor), resolved, uuid.New())
		require.ErrorIs(t, err, tc.want)
		require.Equal(t, uuid.Nil, device)
	}
}

func TestMatrixSessionDeviceRefusesMixedActorsAndMissingInstance(t *testing.T) {
	service, instances, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	mixed := resolved
	mixed.Actor.Requester = uuid.New()
	_, err := service.Admit(ctx, mixed, uuid.New())
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = service.Admit(ctx, resolved, uuid.Nil)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.Zero(t, instances.calls)
}
