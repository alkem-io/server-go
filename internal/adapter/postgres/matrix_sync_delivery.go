package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) MatrixSyncIdle(ctx context.Context) (time.Duration, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (time.Duration, error) {
		if _, err := actorStateKind(ctx, bound, "room_tags"); err != nil {
			return 0, err
		}
		_, idle, err := matrixDeliveryPolicy(ctx, bound)
		return idle, err
	})
}

func (s *Store) ReadMatrixDelivery(ctx context.Context, key uuid.UUID) ([]byte, time.Time, error) {
	var refreshAt time.Time
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadMatrixDeliveryRow, error) {
		purpose, idle, err := matrixDeliveryPolicy(ctx, bound)
		if err != nil {
			return sqlc.ReadMatrixDeliveryRow{}, err
		}
		row, err := bound.q.ReadMatrixDelivery(ctx, sqlc.ReadMatrixDeliveryParams{
			Purpose: purpose, DeliveryKey: key, IdleSeconds: idle.Seconds(), ResumeSeconds: app.MatrixDeliveryResume.Seconds(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.ReadMatrixDeliveryRow{}, nil
		}
		refreshAt = row.UpdatedAt.Add(min(app.MatrixDeliveryRefreshInterval, idle/2))
		return row, err
	})
	return row.Value, refreshAt, err
}

// SaveMatrixDelivery refreshes the retention timestamp and retains the value if the replacement is nil.
func (s *Store) SaveMatrixDelivery(ctx context.Context, key, replaces uuid.UUID, previous, value []byte) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		purpose, idle, err := matrixDeliveryPolicy(ctx, bound)
		if err != nil {
			return false, err
		}
		if previous == nil {
			changed, err := bound.q.CreateMatrixDelivery(ctx, sqlc.CreateMatrixDeliveryParams{
				Kind: purpose, Key: key, Replaces: replaces, Value: value, IdleSeconds: idle.Seconds(),
				ResumeSeconds: app.MatrixDeliveryResume.Seconds(),
			})
			return changed != 0, err
		}
		changed, err := bound.q.UpdateMatrixDelivery(ctx, sqlc.UpdateMatrixDeliveryParams{
			Purpose: purpose, DeliveryKey: key, Previous: previous, Value: value, IdleSeconds: idle.Seconds(),
			ResumeSeconds: app.MatrixDeliveryResume.Seconds(),
		})
		return changed != 0, err
	})
}

// ReleaseMatrixDeliveryStream removes an ended stream's claim from its connection's live record while the record still
// holds it (#22), in one statement.
func (s *Store) ReleaseMatrixDeliveryStream(ctx context.Context, key, stream uuid.UUID) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		purpose, idle, err := matrixDeliveryPolicy(ctx, bound)
		if err != nil {
			return err
		}
		return bound.q.ReleaseMatrixDeliveryStream(ctx, sqlc.ReleaseMatrixDeliveryStreamParams{
			Purpose: purpose, DeliveryKey: key, Stream: stream, IdleSeconds: idle.Seconds(),
			ResumeSeconds: app.MatrixDeliveryResume.Seconds(),
		})
	})
}

// WakeActorSyncs wakes every waiting sync and stream of the actor, on every Core, once committed (#22): a stream that
// took another stream's connection or was changed, or a sign-out the actor's streams must see at once.
func (s *Store) WakeActorSyncs(ctx context.Context, actor uuid.UUID) error {
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		return s.BindView(view).q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
			RoomID: actor, WakeChannel: pgscope.NativeStreamChannel,
		})
	}))
}

func (s *Store) SweepMatrixDelivery(ctx context.Context) (int64, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (int64, error) {
		core, err := bound.ServiceActor(ctx, "core")
		if err != nil {
			return 0, err
		}
		actor := app.ActorFrom(ctx)
		if actor.Requester != core || actor.Effective != core {
			return 0, domain.ErrForbidden
		}
		purpose, idle, err := matrixDeliveryPolicy(ctx, bound)
		if err != nil {
			return 0, err
		}
		return bound.q.SweepMatrixDelivery(ctx, sqlc.SweepMatrixDeliveryParams{Purpose: purpose, IdleSeconds: idle.Seconds(),
			ResumeSeconds: app.MatrixDeliveryResume.Seconds()})
	})
}

func matrixDeliveryPolicy(ctx context.Context, bound *BoundStore) (uuid.UUID, time.Duration, error) {
	purpose, err := bound.q.NativeMatrixPreferenceBinding(ctx, "sync_delivery")
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, 0, domain.ErrKindUnbound
	}
	if err != nil {
		return uuid.Nil, 0, err
	}
	idle, err := bound.SessionDeviceIdle(ctx)
	return purpose, idle, err
}
