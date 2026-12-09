package scope

import (
	"context"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func SetActorContext(ctx context.Context, tx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, identity app.ActingIdentity) error {
	return setActorContext(ctx, tx, identity, false)
}

func setActorContext(ctx context.Context, tx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, identity app.ActingIdentity, write bool) error {
	if err := CheckIdentity(ctx, identity); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, actorStatement(write), identity.Effective, identity.Requester)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrForbidden
	}
	return nil
}

func actorStatement(write bool) string {
	statement := `SELECT
CASE WHEN nullif(current_setting('app.actor',true),'') IS NULL THEN set_config('app.actor',$1::uuid::text,true) ELSE current_setting('app.actor',true) END,
CASE WHEN nullif(current_setting('app.requester',true),'') IS NULL THEN set_config('app.requester',$2::uuid::text,true) ELSE current_setting('app.requester',true) END`
	if write {
		statement += `,set_write_actor($1::uuid)`
	}
	statement += `
WHERE (nullif(current_setting('app.actor',true),'') IS NULL OR current_setting('app.actor',true)=$1::uuid::text)
  AND (nullif(current_setting('app.requester',true),'') IS NULL OR current_setting('app.requester',true)=$2::uuid::text)`
	return statement
}
