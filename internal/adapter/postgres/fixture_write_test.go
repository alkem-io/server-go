package postgres

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// Raw SQL fixtures own their transaction instead of entering Source.Write.
func bindFixtureWriter(ctx context.Context, tx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, actor uuid.UUID) error {
	caller := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: caller.Requester, Effective: caller.Effective}
	if err := pgscope.CheckIdentity(ctx, identity); err != nil {
		return err
	}
	if caller.Effective != actor {
		return domain.ErrForbidden
	}
	if err := pgscope.SetActorContext(ctx, tx, identity); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT set_write_actor($1::uuid)`, actor); err != nil {
		return mapErr(err)
	}
	return nil
}
