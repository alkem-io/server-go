package app

import (
	"context"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

func WithRequestLogger(ctx context.Context, logger *zap.Logger) context.Context {
	return logging.WithLogger(ctx, logger)
}

func RequestLogger(ctx context.Context) *zap.Logger {
	return logging.Logger(ctx)
}
