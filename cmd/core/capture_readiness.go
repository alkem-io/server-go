package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/alkem-io/server-go/internal/adapter/kratoscapture"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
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

func (r *identityCaptureRuntime) serve(ctx context.Context, httpServer func(context.Context) error) error {
	group, serving := errgroup.WithContext(ctx)
	group.Go(func() error {
		return logging.Diagnostic("run Kratos identity capture").Wrap(r.run(serving))
	})
	group.Go(func() error { return httpServer(serving) })
	err := group.Wait()
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

func (r *identityCaptureRuntime) run(ctx context.Context) error {
	for ctx.Err() == nil {
		err := r.service.Run(ctx, r.config.PollInterval)
		if ctx.Err() != nil {
			break
		}
		if !captureDatabaseInterrupted(err) {
			return err
		}
		r.service.Logger.Warn("Kratos capture database interrupted, retrying",
			logging.ErrorDetails(logging.Diagnostic("capture database connection lost").Annotate(err)))
		select {
		case <-ctx.Done():
		case <-time.After(r.config.PollInterval):
		}
	}
	return ctx.Err()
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
