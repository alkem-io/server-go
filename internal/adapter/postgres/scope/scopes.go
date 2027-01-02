package scope

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Source) Unbound() Unbound { return Unbound{q: sqlc.New(poolQueries{s.pool})} }

func (s *Source) Read(ctx context.Context, bound time.Duration, options pgx.TxOptions, read func(context.Context, *View) error) error {
	if options.AccessMode != "" && options.AccessMode != pgx.ReadOnly {
		return domain.ErrInvalid
	}
	options.AccessMode = pgx.ReadOnly
	actor := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}
	if err := CheckIdentity(ctx, identity); err != nil {
		return err
	}
	if op, _ := ctx.Value(operationReadKey{}).(*operationRead); op != nil && s.Same(op.source) {
		if err := checkAcquisition(ctx, "operation read"); err != nil {
			return err
		}
		return (&View{held: &op.held}).Use(ctx, read)
	}
	return run(ctx, s.pool, bound, options, func(ctx context.Context, tx *transaction) error {
		if err := SetActorContext(ctx, tx.tx, identity); err != nil {
			return err
		}
		tx.binding.identity = identity
		view, err := tx.view(ctx)
		if err != nil {
			return err
		}
		return read(ctx, view)
	})
}

func (s *Source) Write(ctx context.Context, bound time.Duration, write func(context.Context, *View) error) error {
	return runWrite(ctx, s.pool, bound, write)
}

// PlatformWrite runs trusted platform work in one transaction without an acting user.
func (s *Source) PlatformWrite(ctx context.Context, bound time.Duration, write func(context.Context, *View) error) error {
	return run(ctx, s.pool, bound, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}, func(ctx context.Context, tx *transaction) error {
		view, err := tx.view(ctx)
		if err != nil {
			return err
		}
		return write(ctx, view)
	})
}

type Session struct{ connection *pgx.Conn }

func (s *Session) Unbound() Unbound { return Unbound{q: sqlc.New(s.connection)} }
func (s *Session) Write(ctx context.Context, bound time.Duration, write func(context.Context, *View) error) error {
	return runWrite(ctx, s.connection, bound, write)
}

func runWrite(ctx context.Context, source interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, bound time.Duration, write func(context.Context, *View) error) error {
	actor := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}
	if err := CheckIdentity(ctx, identity); err != nil {
		return err
	}
	return run(ctx, source, bound, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}, func(ctx context.Context, tx *transaction) error {
		if actor.Anonymous {
			return domain.ErrForbidden
		}
		if err := setActorContext(ctx, tx.tx, identity, true); err != nil {
			return err
		}
		tx.binding.identity = identity
		view, err := tx.view(ctx)
		if err != nil {
			return err
		}
		return write(ctx, view)
	})
}

func (s *Source) WithSession(ctx context.Context, lockTimeout time.Duration, use func(context.Context, *Session) error) error {
	if err := checkAcquisition(ctx, "session"); err != nil {
		return err
	}
	config := s.pool.Config().ConnConfig.Copy()
	if lockTimeout > 0 {
		config.RuntimeParams["lock_timeout"] = strconv.FormatInt(lockTimeout.Milliseconds(), 10)
	}
	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return err
	}
	// The close outlives a cancelled request so the server still gets its Terminate, for at most the connection's own
	// DB_TRANSACTION_TIMEOUT (the operator's measured bound); pgconn closes the socket when that ends it.
	defer func(ctx context.Context) {
		ctx = context.WithoutCancel(ctx)
		if s.bound > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.bound)
			defer cancel()
		}
		_ = connection.Close(ctx)
	}(ctx)
	return use(ctx, &Session{connection: connection})
}
