package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ReadMatrixDevicePublicKeys(ctx context.Context, actors []uuid.UUID) ([]app.MatrixDevicePublicKey, error) {
	if _, err := matrixPublicKeyDevice(ctx); err != nil {
		return nil, err
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.MatrixDevicePublicKey, error) {
		rows, err := bound.q.NativeMatrixDevicePublicKeys(ctx, actors)
		if err != nil {
			return nil, mapErr(err)
		}
		out := make([]app.MatrixDevicePublicKey, 0, len(rows))
		for _, row := range rows {
			out = append(out, app.MatrixDevicePublicKey{Actor: row.EntityID, Device: row.StateKey, Value: row.Value})
		}
		return out, nil
	})
}

func (s *Store) SetMatrixDevicePublicKey(ctx context.Context, value json.RawMessage) error {
	device, err := matrixPublicKeyDevice(ctx)
	if err != nil {
		return err
	}
	if err := s.schemas.Validate("native", "matrix_public_keys", value); err != nil {
		return domain.ErrInvalid
	}
	return mapErr(s.inTx(ctx, s.source, func(ctx context.Context, view *pgscope.View) error {
		bound := s.BindView(view)
		if err := bound.SetMessageIdentity(ctx); err != nil {
			return err
		}
		if err := bound.AssertDeviceBinding(ctx, nil); err != nil {
			return err
		}
		n, err := bound.q.SetNativeMatrixDevicePublicKey(ctx, sqlc.SetNativeMatrixDevicePublicKeyParams{Device: device, Value: value})
		if err == nil && n == 0 {
			return domain.ErrKindUnbound
		}
		return err
	}))
}

func matrixPublicKeyDevice(ctx context.Context) (string, error) {
	identity, ok := app.MessageIdentityFrom(ctx)
	if !ok || identity.Authority != app.MessageAuthorityBearer || app.ActorFrom(ctx).Anonymous {
		return "", domain.ErrForbidden
	}
	return identity.DeviceID, nil
}
