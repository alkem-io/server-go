package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) TypingPolicy(ctx context.Context, room uuid.UUID) (app.NativeTypingPolicy, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.NativeTypingPolicy, error) {
		_, err := bound.q.NativeMessageSendAllowed(ctx, sqlc.NativeMessageSendAllowedParams{
			Room: room, Privilege: sqlc.AuthzPrivilegeCREATEMESSAGE, EventKind: "text",
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return app.NativeTypingPolicy{}, nil
		}
		if err != nil {
			return app.NativeTypingPolicy{}, err
		}
		maximum := bound.deployment.Matrix.TypingTimeoutMax
		return app.NativeTypingPolicy{Allowed: true, TimeoutDefault: min(app.NativeTypingTimeoutDefault, maximum), TimeoutMax: maximum}, nil
	})
}
