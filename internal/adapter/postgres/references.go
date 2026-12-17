package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type references struct{ *transaction }

func (t *transaction) References() app.ReferenceRepository { return references{t} }

func (r references) Role(ctx context.Context, owner uuid.UUID, role string) (app.ReferenceRole, error) {
	row, err := r.q.ReferenceRole(ctx, sqlc.ReferenceRoleParams{Owner: owner, Role: role})
	if err != nil {
		return app.ReferenceRole{}, mapErr(err)
	}
	var cardinality struct{ Min, Max *int32 }
	if err := json.Unmarshal(row.Cardinality, &cardinality); err != nil {
		return app.ReferenceRole{}, fmt.Errorf("reference role %q cardinality: %w", role, err)
	}
	return app.ReferenceRole{Declared: row.Declared, Applicable: row.Applicable, WritePrivilege: row.WritePrivilege,
		TargetTypes: row.TargetTypes, MinTargets: cardinality.Min, MaxTargets: cardinality.Max, Curated: row.Curated}, nil
}

func (r references) ReferenceTargetsByID(ctx context.Context, targets []uuid.UUID) (map[uuid.UUID]app.ReferenceTarget, error) {
	rows, err := r.q.ReferenceTargetTypes(ctx, targets)
	if err != nil {
		return nil, mapErr(err)
	}
	types := make(map[uuid.UUID]app.ReferenceTarget, len(rows))
	for _, row := range rows {
		types[row.ID] = app.ReferenceTarget{Type: row.EntityType, TopLevel: row.TopLevel}
	}
	return types, nil
}

func (r references) ReferenceTargets(ctx context.Context, owner uuid.UUID, role string) ([]uuid.UUID, error) {
	targets, err := r.q.OwnerReferenceTargets(ctx, sqlc.OwnerReferenceTargetsParams{Owner: owner, Role: role})
	return targets, mapErr(err)
}

func (r references) Replace(ctx context.Context, owner uuid.UUID, role string, targets []uuid.UUID) error {
	if err := r.q.ReplaceOwnerReferences(ctx, sqlc.ReplaceOwnerReferencesParams{Owner: owner, Role: role, Targets: targets}); err != nil {
		return mapErr(err)
	}
	if role == "host" {
		r.recordAccessChange(accessSubtree, entity.PlatformID)
	} else {
		r.recordAccessChange(accessSubtree, owner)
	}
	return nil
}
