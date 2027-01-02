package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r spaceWrites) TransferAdmission(ctx context.Context, id, account uuid.UUID) (app.TransferAdmission, error) {
	row, err := r.q.TransferAdmission(ctx, sqlc.TransferAdmissionParams{ID: id, Account: account, LicensingTypes: r.registry.licensingTypes})
	return app.TransferAdmission{Source: row.Source, ResourceType: row.ResourceType,
		Offer: row.Offer, Accept: row.Accept, Capacity: row.Capacity, Audit: row.Audit}, mapErr(err)
}

func (r spaceWrites) TransferParent(ctx context.Context, id, source, target uuid.UUID) error {
	n, err := r.q.TransferParent(ctx, sqlc.TransferParentParams{ID: id, Source: source, Target: target})
	if err == nil && n != 1 {
		return domain.ErrConflict
	}
	r.recordAccessChange(accessSubtree, id)
	return mapErr(err)
}
