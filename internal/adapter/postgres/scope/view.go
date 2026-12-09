package scope

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// View is the SQL capability granted by a checked transaction entry.
type View struct {
	held *transaction
}

func (t *transaction) view(ctx context.Context) (*View, error) {
	v := &View{held: t}
	if err := v.authorizationTypes(ctx); err != nil {
		return nil, err
	}
	return v, nil
}
func (v *View) check(ctx context.Context) error {
	if v == nil || v.held == nil {
		return app.ErrActorUnbound
	}
	return v.held.checkContext(ctx)
}
func (t *transaction) checkContext(ctx context.Context) error {
	if t.closed || t.binding.failure != nil {
		return app.ErrActorUnbound
	}
	if t.binding.identity.Requester == uuid.Nil {
		return nil
	}
	actor := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}
	if err := CheckIdentity(ctx, identity); err != nil {
		return err
	}
	if identity != t.binding.identity {
		return app.ErrActorUnbound
	}
	return nil
}

func (v *View) Use(ctx context.Context, fn func(context.Context, *View) error) error {
	if err := v.check(ctx); err != nil {
		return err
	}
	ctx, cancel := v.held.context(ctx)
	defer cancel()
	return fn(context.WithValue(ctx, transactionContextKey{}, true), v)
}
func (v *View) Exec(ctx context.Context, statement string, args ...any) (pgconn.CommandTag, error) {
	if err := v.check(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	return v.held.exec(ctx, statement, args...)
}
func (v *View) Query(ctx context.Context, statement string, args ...any) (pgx.Rows, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.held.query(ctx, statement, args...)
}
func (v *View) QueryRow(ctx context.Context, statement string, args ...any) pgx.Row {
	if err := v.check(ctx); err != nil {
		return refusedRow{err}
	}
	return v.held.queryRow(ctx, statement, args...)
}

// AfterCommit runs a best-effort callback only after the enclosing transaction commits.
func (v *View) AfterCommit(run func(context.Context)) {
	v.held.afterCommit = append(v.held.afterCommit, run)
}

func (v *View) WithSavepoint(ctx context.Context, fn func(context.Context, *View) error) error {
	return v.Use(ctx, func(ctx context.Context, _ *View) error {
		if v.held.operation != nil {
			return domain.ErrInvalid
		}
		nested, err := v.held.tx.Begin(ctx)
		if err != nil {
			return err
		}
		child := &transaction{tx: nested, deadline: v.held.deadline, binding: v.held.binding}
		defer func() { child.closed = true }()
		view, err := child.view(ctx)
		if err == nil {
			err = fn(ctx, view)
		}
		if err != nil {
			if lifecycle := errors.Join(nested.Rollback(ctx), ctx.Err()); lifecycle != nil {
				v.held.binding.failure = errors.Join(v.held.binding.failure, err, lifecycle)
				return v.held.binding.failure
			}
			return err
		}
		if lifecycle := errors.Join(nested.Commit(ctx), ctx.Err()); lifecycle != nil {
			v.held.binding.failure = errors.Join(v.held.binding.failure, lifecycle)
			return v.held.binding.failure
		}
		v.held.afterCommit = append(v.held.afterCommit, child.afterCommit...)
		return nil
	})
}
