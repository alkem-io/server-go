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

func TestMatrixSessionDeviceIsTheSessionsOneDevice(t *testing.T) {
	service, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	a, err := service.Admit(ctx, resolved)
	require.NoError(t, err)
	again, err := service.Admit(ctx, resolved)
	require.NoError(t, err)
	require.Equal(t, a, again)
	namespace := uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")
	require.Equal(t, uuid.NewSHA1(namespace, []byte(resolved.SessionID)), a)
	resolved.SessionID = uuid.NewString()
	otherSession, err := service.Admit(ctx, resolved)
	require.NoError(t, err)
	require.NotEqual(t, a, otherSession)
}

func TestMatrixSessionDeviceRefusesMixedActors(t *testing.T) {
	service, resolved := matrixDeviceService()
	ctx := WithActor(t.Context(), resolved.Actor)
	mixed := resolved
	mixed.Actor.Requester = uuid.New()
	_, err := service.Admit(ctx, mixed)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = service.Admit(t.Context(), resolved)
	require.ErrorIs(t, err, domain.ErrKindUnbound, "an anonymous context is not the resolved actor")
}
