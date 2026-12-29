package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/kratoscapture"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type identityCaptureRuntime struct {
	service *app.IdentityCaptureService
	source  *kratoscapture.Source
	config  config.IdentityCapture
}

func openIdentityCapture(ctx context.Context, cfg config.IdentityCapture, timeout time.Duration) (*identityCaptureRuntime, error) {
	if cfg.PollInterval <= 0 {
		return nil, logging.Diagnostic("IDENTITY_CAPTURE_POLL_INTERVAL is required and must be a positive duration")
	}
	readiness, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	source, err := kratoscapture.Open(readiness, cfg.DatabaseURL)
	if err != nil {
		return nil, logging.Diagnostic("kratos capture readiness").Wrap(err)
	}
	return &identityCaptureRuntime{source: source, config: cfg}, nil
}

func (r *identityCaptureRuntime) initialize(ctx context.Context, store *postgres.Store, provider app.IdentityCaptureProvider,
	coreActor uuid.UUID, timeout time.Duration, logger *zap.Logger) error {
	r.service = &app.IdentityCaptureService{Source: r.source, Repository: store, Identities: provider, Logger: logger,
		Registration: app.IdentityProvisioner{Repository: store, Provider: provider, Timeout: timeout, CoreServiceActor: coreActor}}
	return r.service.Bootstrap(ctx)
}

// serve runs identity capture beside HTTP serving and never lets it end serving: a failed pass is logged with its stage
// and error class and retried after the poll interval, so a missing capture keeps projection stopped, not Core.
func (r *identityCaptureRuntime) serve(ctx context.Context, httpServer func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	var capture sync.WaitGroup
	capture.Go(func() {
		app.TickLoop(ctx, r.config.PollInterval, 0, func(ctx context.Context) error {
			return r.service.Run(ctx, r.config.PollInterval)
		}, r.captureFailed)
	})
	defer func() { cancel(); capture.Wait() }()
	return httpServer(ctx)
}

// captureFailed reports one failed capture pass: a lost capture database connection is expected while Kratos
// restarts; any other failure, a missing or mismatched capture included, is an alarm.
func (r *identityCaptureRuntime) captureFailed(cause any, panicked bool) {
	err, _ := cause.(error)
	class := captureErrorClass(err)
	if panicked {
		class = fmt.Sprintf("panic %T", cause)
	}
	fields := []zap.Field{zap.String("class", class), logging.ErrorDetails(err)}
	if class == "database interrupted" {
		r.service.Logger.Warn("identity capture interrupted, retrying", fields...)
		return
	}
	r.service.Logger.Error("identity capture failed, projection waits for the next pass", fields...)
}

func captureErrorClass(err error) string {
	if captureDatabaseInterrupted(err) {
		return "database interrupted"
	}
	for _, class := range []error{domain.ErrUnavailable, domain.ErrConflict, domain.ErrInvalid, domain.ErrNotFound} {
		if errors.Is(err, class) {
			return class.Error()
		}
	}
	return "other"
}

func captureDatabaseInterrupted(err error) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case "25P04", "53200", "53300", "57P01", "57P02", "57P03":
			return true
		}
		return strings.HasPrefix(pgErr.Code, "08")
	}
	_, network := errors.AsType[*net.OpError](err)
	return network || pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, pgconn.ErrConnClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (r *identityCaptureRuntime) close(ctx context.Context, timeout time.Duration, logger *zap.Logger) {
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := r.source.Close(closing); err != nil {
		logger.Warn("kratos capture close failed", zap.Error(err))
	}
}
