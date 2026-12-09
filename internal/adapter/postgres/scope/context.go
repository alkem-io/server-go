package scope

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type transactionContextKey struct{}

var ErrNestedAcquisition = errors.New("database acquisition inside a bound transaction")

func CheckIdentity(ctx context.Context, identity app.ActingIdentity) error {
	if identity.Requester == uuid.Nil || identity.Effective == uuid.Nil {
		app.RequestLogger(ctx).Error("unbound actor context", zap.Error(app.ErrActorUnbound))
		return app.ErrActorUnbound
	}
	return nil
}
func checkAcquisition(ctx context.Context, operation string) error {
	if held, _ := ctx.Value(transactionContextKey{}).(bool); held {
		app.RequestLogger(ctx).Error("nested PostgreSQL acquisition", zap.String("query", operation), zap.Error(ErrNestedAcquisition))
		return ErrNestedAcquisition
	}
	return nil
}
