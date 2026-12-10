package consumers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/reporting"
)

func Core(ctx context.Context, t *testing.T, store interface {
	app.ActivityRepository
	app.MembershipRepository
	app.ServiceActors
	MaterializeNotification(context.Context, int64, string) (bool, error)
}) map[string]app.ConsumerHandler {
	t.Helper()
	actor, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	return map[string]app.ConsumerHandler{
		app.GeocodingCapability:        &app.GeocodingConsumer{},
		reporting.Capability:           &reporting.Handler{},
		"search":                       lifecycleUnavailable{},
		"search-reindex":               lifecycleUnavailable{},
		app.ActivityHandlerName:        app.NewActivityConsumer(store, actor, zap.NewNop()),
		app.InvitationClaimHandlerName: &app.InvitationClaimConsumer{Repo: store, Actor: actor},
		app.ActorLifecycleHandlerName:  lifecycleUnavailable{},
		app.MatrixRevocationHandler:    lifecycleUnavailable{},
		app.VCInvocationHandler:        vcUnavailable{},
		app.NotificationHandlerName: &app.NotificationConsumer{
			Apply: store.MaterializeNotification, Actor: actor, Logger: zap.NewNop(), Origin: "https://alkemio.example.test",
		},
	}
}

type lifecycleUnavailable struct{}

func (lifecycleUnavailable) Handle(context.Context, app.OutboxMessage) error {
	return errors.New("the registry fixture has no provider lifecycle worker")
}

type vcUnavailable struct{}

func (vcUnavailable) Handle(context.Context, app.OutboxMessage) error {
	return errors.New("the registry fixture has no VC engine")
}
