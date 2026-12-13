package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) WithOrganizationVerification(ctx context.Context, fn func(context.Context, app.OrganizationVerificationTx) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return fn(ctx, &transaction{BoundStore: bound})
	})
}

func (t *transaction) VerificationEdge(ctx context.Context, id uuid.UUID, event string) (app.VerificationEdge, error) {
	row, err := t.q.OrganizationVerificationEdge(ctx, sqlc.OrganizationVerificationEdgeParams{ID: id, Event: event})
	return app.VerificationEdge{Current: row.CurrentState, Next: row.NextState, Privilege: row.Privilege, At: row.At,
		RequestedAt: row.VerificationRequestedAt, VerifiedAt: row.VerifiedAt, VerifiedBy: row.VerifiedBy}, mapErr(err)
}

func (t *transaction) ApplyVerification(ctx context.Context, id uuid.UUID, edge app.VerificationEdge) error {
	rows, err := t.q.ApplyOrganizationVerification(ctx, sqlc.ApplyOrganizationVerificationParams{ID: id, CurrentState: edge.Current,
		NextState: edge.Next, RequestedAt: edge.RequestedAt, VerifiedAt: edge.VerifiedAt, VerifiedBy: edge.VerifiedBy})
	if err == nil && rows == 0 {
		return domain.ErrConflict
	}
	return mapErr(err)
}
