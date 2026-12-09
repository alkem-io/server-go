package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (t *identityProjectionTx) UnfinishedEmailChange(ctx context.Context) (*uuid.UUID, error) {
	id, err := t.q.UnfinishedEmailChange(ctx, t.subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapErr(err)
	}
	return &id, nil
}
