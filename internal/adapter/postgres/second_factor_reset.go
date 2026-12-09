package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

func (t *identityProjectionTx) CutoffPlatformSessions(ctx context.Context, authentication uuid.UUID) (time.Time, error) {
	cutoff, err := t.q.CutoffPlatformSessions(ctx, sqlc.CutoffPlatformSessionsParams{ActorID: t.subject, AuthenticationID: authentication})
	return cutoff, mapErr(err)
}
