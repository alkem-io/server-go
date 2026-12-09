package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMatrixAccessRequiresTheCanonicalResolution(t *testing.T) {
	actor := ActorContext{Requester: uuid.New(), Effective: uuid.New()}
	ctx := WithActor(t.Context(), actor)
	expiry := time.Date(2035, 1, 2, 3, 4, 5, 678000000, time.UTC)
	valid := SessionResolution{State: SessionValid, Actor: actor, ExpiresAt: expiry}
	service := &MatrixAccessService{UserID: func(id uuid.UUID) string {
		require.Equal(t, actor.Effective, id)
		return "formatted-matrix-address"
	}, SessionBaseURL: "https://platform.test/api/matrix"}
	metadata, err := service.Metadata(WithSessionResolution(ctx, valid))
	require.NoError(t, err)
	require.Equal(t, &MatrixAccess{UserID: "formatted-matrix-address", SessionBaseURL: service.SessionBaseURL, ExpiresAt: expiry}, metadata)
	_, err = service.Metadata(ctx)
	require.ErrorIs(t, err, ErrActorUnbound)
	_, err = service.Metadata(WithSessionResolution(context.Background(), valid))
	require.ErrorIs(t, err, ErrActorUnbound)
	for _, invalid := range []SessionResolution{
		{State: SessionInvalid, Actor: actor, ExpiresAt: expiry},
		{State: SessionValid, Actor: actor},
		{State: SessionValid, Actor: ActorContext{Requester: uuid.New(), Effective: actor.Effective}, ExpiresAt: expiry},
		{State: SessionValid, Actor: ActorContext{Requester: actor.Requester, Effective: uuid.New()}, ExpiresAt: expiry},
	} {
		_, err = service.Metadata(WithSessionResolution(ctx, invalid))
		require.ErrorIs(t, err, ErrActorUnbound)
	}
	metadata, err = service.Metadata(WithActor(t.Context(), ActorContext{Anonymous: true}))
	require.NoError(t, err)
	require.Nil(t, metadata)
}
