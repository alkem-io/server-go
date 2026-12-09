package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type deniedProjectionRepository struct {
	called bool
	err    error
}

func (r *deniedProjectionRepository) ProjectedNodes(context.Context, app.ProjectionQuery) ([]app.ProjectedNode, error) {
	r.called = true
	return nil, r.err
}

func (r *deniedProjectionRepository) WorldReadable(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error) {
	r.called = true
	return nil, r.err
}

func TestNativeProjectionRejectsMissingAndSpoofedActors(t *testing.T) {
	actor := uuid.New()
	for _, ctx := range []context.Context{
		context.Background(),
		app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor, Anonymous: true}),
		app.WithActor(context.Background(), app.ActorContext{}),
		app.WithActor(context.Background(), app.ActorContext{Effective: actor}),
		app.WithActor(context.Background(), app.ActorContext{Requester: actor}),
		app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: uuid.New()}),
	} {
		repository := &deniedProjectionRepository{}
		service := app.NativeProjectionService{Repository: repository}
		_, err := service.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: actor})
		require.ErrorIs(t, err, domain.ErrForbidden)
		require.False(t, repository.called)
	}
}

func TestNativeProjectionReportsDependencyFailure(t *testing.T) {
	actor := uuid.New()
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor})
	repository := &deniedProjectionRepository{err: errors.New("projection unavailable")}
	service := app.NativeProjectionService{Repository: repository}
	_, err := service.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: actor})
	require.ErrorIs(t, err, repository.err)
}

func TestNativeProjectionAnonymousRequiresItsOwnBoundIdentityAndExplicitIDs(t *testing.T) {
	anonymous := app.WithActor(context.Background(), app.ActorContext{Anonymous: true})
	for _, ctx := range []context.Context{
		context.Background(),
		app.WithActor(context.Background(), app.ActorContext{Requester: uuid.New(), Effective: uuid.New()}),
		anonymous,
	} {
		repository := &deniedProjectionRepository{err: errors.New("projection unavailable")}
		service := app.NativeProjectionService{Repository: repository}
		_, err := service.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: entity.AnonymousActorID})
		require.ErrorIs(t, err, domain.ErrForbidden)
		require.False(t, repository.called)
		_, err = service.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: entity.AnonymousActorID, IDs: []uuid.UUID{uuid.New()}})
		if app.ActorFrom(ctx).Anonymous {
			require.ErrorIs(t, err, repository.err)
			require.True(t, repository.called)
		} else {
			require.ErrorIs(t, err, domain.ErrForbidden)
			require.False(t, repository.called, "an anonymous verdict cannot select an authenticated caller's content")
		}
	}
}

func TestNativeV01PublicReadKeepsCheckedBoundaryOnEmptySelection(t *testing.T) {
	repository := &deniedProjectionRepository{err: errors.New("projection unavailable")}
	service := app.NativeProjectionService{Repository: repository}
	readable, err := service.WorldReadable(context.Background(), nil)
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Nil(t, readable)
	require.False(t, repository.called)
	readable, err = service.WorldReadable(context.Background(), []uuid.UUID{})
	require.ErrorIs(t, err, repository.err)
	require.Nil(t, readable)
	require.True(t, repository.called)
	readable, err = service.WorldReadable(context.Background(), []uuid.UUID{uuid.New()})
	require.ErrorIs(t, err, repository.err)
	require.Nil(t, readable)
	require.True(t, repository.called)
}
