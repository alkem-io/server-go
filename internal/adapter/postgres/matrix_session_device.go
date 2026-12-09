package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) MatrixSessionPolicy(context.Context) (app.MatrixSessionPolicy, error) {
	policy := s.deployment.Matrix.Session
	return app.MatrixSessionPolicy{MaxDevices: int(policy.MaxDevices), IdleWindow: policy.DeviceIdle}, nil
}
