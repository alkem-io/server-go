package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/migrations"
)

func coreServiceActor(ctx context.Context, actors app.ServiceActors) (uuid.UUID, error) {
	id, err := actors.ServiceActor(ctx, "core")
	if err != nil {
		return uuid.Nil, logging.Diagnostic("core service identity").Wrap(err)
	}
	return id, nil
}

func assertDatabaseRuntime(ctx context.Context, pool migrations.SchemaReader, transactionTimeout time.Duration) error {
	var jit, plans string
	var enforced int64
	if err := pool.QueryRow(ctx, "SELECT current_setting('jit'), current_setting('plan_cache_mode'), (extract(epoch FROM current_setting('transaction_timeout')::interval)*1000)::bigint").Scan(&jit, &plans, &enforced); err != nil {
		return logging.Diagnostic("database runtime").Wrap(err)
	}
	if jit != "off" {
		return logging.Diagnostic("database runtime: jit must be off").Annotate(fmt.Errorf("database runtime: jit must be off, got %q", jit))
	}
	if plans != "force_generic_plan" {
		return logging.Diagnostic("database runtime: plan_cache_mode must be force_generic_plan").Annotate(fmt.Errorf("database runtime: plan_cache_mode must be force_generic_plan, got %q", plans))
	}
	if enforced != transactionTimeout.Milliseconds() {
		return logging.Diagnostic(fmt.Sprintf("database runtime: transaction_timeout must be %s, server enforces %dms", transactionTimeout, enforced))
	}
	return nil
}

func openDatabase(ctx context.Context, database config.DB) (*pgxpool.Pool, error) {
	return openTracedDatabase(ctx, database, postgres.QueryTracer(false))
}

func openTracedDatabase(ctx context.Context, database config.DB, tracer pgx.QueryTracer) (*pgxpool.Pool, error) {
	settings, err := database.PoolConfig()
	if err != nil {
		return nil, logging.Diagnostic("db config").Wrap(err)
	}
	if settings.MaxConns < 2 {
		return nil, logging.Diagnostic("outbox relay requires at least two database connections")
	}
	settings.ConnConfig.Tracer = tracer
	// Check readiness on the connection that loads the pool's codec definitions.
	conn, err := pgx.ConnectConfig(ctx, settings.ConnConfig)
	if err != nil {
		return nil, logging.Diagnostic("database runtime").Wrap(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if err := assertDatabaseRuntime(ctx, conn, database.TransactionTimeout); err != nil {
		return nil, err
	}
	readiness, cancel := context.WithTimeout(ctx, database.TransactionTimeout)
	defer cancel()
	if err := migrations.Check(readiness, conn); err != nil {
		return nil, logging.Diagnostic("db readiness").Wrap(err)
	}
	if err := scope.PrepareAuthorizationPool(readiness, conn, settings); err != nil {
		return nil, logging.Diagnostic("prepare database authorization types").Annotate(err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, logging.Diagnostic("db pool").Wrap(err)
	}
	if err := prepareFloor(ctx, pool, database.TransactionTimeout); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// prepareFloor waits, before core is ready, for the floor pgxpool opens in the background as it starts (MinConns), each
// connection prepared by its AfterConnect: no request is the one that opens or prepares a connection. A floor that does
// not open within the bound stops startup with the cause.
func prepareFloor(ctx context.Context, pool *pgxpool.Pool, bound time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	for pool.Stat().IdleConns() < pool.Config().MinConns {
		select {
		case <-ctx.Done():
			cause := pool.Ping(context.WithoutCancel(ctx))
			return logging.Diagnostic(fmt.Sprintf("db pool: the floor of %d connections did not open within %s", pool.Config().MinConns, bound)).Wrap(errors.Join(ctx.Err(), cause))
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}
