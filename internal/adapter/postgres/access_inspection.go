package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) InspectAccess(ctx context.Context, actor, target uuid.UUID, selection app.AccessInspectionSelection) (*app.AccessInspection, error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.InspectAccessRow, error) {
		return bound.q.InspectAccess(ctx, sqlc.InspectAccessParams{
			Actor: actor, Target: target, NeedVerdicts: selection.Privileges || selection.Proofs, NeedProofs: selection.Proofs,
		})
	})
	switch {
	case err != nil:
		return nil, mapErr(err)
	case !row.SAdmitted:
		return nil, domain.ErrForbidden
	case !row.Valid:
		return nil, domain.ErrInvalid
	}
	inspection := &app.AccessInspection{Actor: actor, Target: target,
		Privileges: make([]app.AuthorizationPrivilege, 0, len(row.Decisions)), Proofs: []app.AuthorizationProof{}}
	if !row.Live {
		var reason app.AccessInspectionReason
		switch row.SubjectState {
		case "parked":
			reason = app.AccessInspectionReasonParked
		case "disabled":
			reason = app.AccessInspectionReasonInactive
		default:
			return nil, fmt.Errorf("unmapped inspection subject state %q", row.SubjectState)
		}
		inspection.SubjectReason = &reason
	}
	for _, decision := range row.Decisions {
		if decision.Allowed && decision.Privilege != nil {
			inspection.Privileges = append(inspection.Privileges, *decision.Privilege)
			inspection.Proofs = append(inspection.Proofs, decision.Proofs...)
		}
	}
	return inspection, nil
}
