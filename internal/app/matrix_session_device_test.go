package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func matrixDeviceService() (*MatrixSessionDeviceService, SessionResolution) {
	actor := uuid.New()
	resolved := SessionResolution{State: SessionValid, SessionID: uuid.NewString(), Actor: ActorContext{Requester: actor, Effective: actor}}
	return &MatrixSessionDeviceService{}, resolved
}

func TestMatrixSessionDeviceSharesIdentityAndAdmitsEachTab(t *testing.T) {
	service, resolved := matrixDeviceService()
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
	namespace := uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")
	require.Equal(t, uuid.NewSHA1(namespace, []byte(resolved.SessionID)), a)
	resolved.SessionID = uuid.NewString()
	otherSession, err := service.Admit(ctx, resolved, first)
	require.NoError(t, err)
	require.NotEqual(t, a, otherSession)
}

// Tabs that close without releasing, and app launches that start with an empty instance, must never use up a
// session: every new instance is admitted to the same device, however many came before.
func TestMatrixSessionDeviceAdmitsUnreleasedInstancesWithoutLimit(t *testing.T) {
	service, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	want := uuid.NewSHA1(matrixSessionDeviceNamespace, []byte(resolved.SessionID))
	for range 200 {
		device, err := service.Admit(ctx, resolved, uuid.New())
		require.NoError(t, err)
		require.Equal(t, want, device)
	}
}

func TestMatrixSessionDeviceRefusesMixedActorsAndMissingInstance(t *testing.T) {
	service, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	mixed := resolved
	mixed.Actor.Requester = uuid.New()
	_, err := service.Admit(ctx, mixed, uuid.New())
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = service.Admit(ctx, resolved, uuid.Nil)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = service.Admit(t.Context(), resolved, uuid.New())
	require.ErrorIs(t, err, domain.ErrKindUnbound, "an anonymous context is not the resolved actor")
}
