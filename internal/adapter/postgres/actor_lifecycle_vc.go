package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (t *transaction) ParkVirtualContributors(ctx context.Context, ids []uuid.UUID, expectedSource *uuid.UUID) error {
	return t.parkVirtualContributors(ctx, ids, expectedSource, app.ParkKept)
}

func (t *transaction) ScrubVirtualContributors(ctx context.Context, ids []uuid.UUID, expectedSource *uuid.UUID) error {
	return t.parkVirtualContributors(ctx, ids, expectedSource, app.ParkScrub)
}

func (t *transaction) parkVirtualContributors(ctx context.Context, ids []uuid.UUID, expectedSource *uuid.UUID, mode app.ParkMode) error {
	if len(ids) == 0 {
		return nil
	}
	blocked, err := t.q.VCParkingHolderBlocked(ctx, ids)
	if err != nil {
		return err
	}
	if blocked {
		return &app.ParkingRefusal{Code: "ACCOUNT_DELETION_BLOCKED", Message: "actor deletion is blocked"}
	}
	rows, err := t.q.ReadVCParkingState(ctx, sqlc.ReadVCParkingStateParams{
		Actors: ids, ExpectedSource: expectedSource,
	})
	if err := lifecycleRowsChanged(int64(len(rows)), len(ids), err); err != nil {
		return err
	}
	var personas []uuid.UUID
	if mode == app.ParkScrub {
		personas, err = t.retireVCKnowledge(ctx, rows, false)
		if err != nil {
			return err
		}
	}
	actor := app.ActorFrom(ctx)
	if err := t.parkLiveActors(ctx, ids, "virtual_contributor", mode, actor.Effective, nil, expectedSource); err != nil {
		return err
	}
	if err := t.finishParkingRequests(ctx, ids, actor.Effective); err != nil {
		return err
	}
	if mode == app.ParkScrub {
		if err := t.q.DeleteParkedVCPersonas(ctx, personas); err != nil {
			return err
		}
		if err := t.scrubParkedActors(ctx, ids, ""); err != nil {
			return err
		}
	}

	entry := app.ActorLifecycleAudit("virtual_contributor", mode, "actor_parked", false)
	payload, err := admitAudit(ctx, t.q, entry, entry.Outcome)
	if err != nil {
		return err
	}
	if err := t.q.AppendParkingAudit(ctx, sqlc.AppendParkingAuditParams{
		Actors: ids, Category: string(entry.Category), Action: entry.Action, Outcome: string(entry.Outcome),
		Initiator: actor.Requester, Effective: actor.Effective, Payload: payload,
	}); err != nil {
		return err
	}
	return app.EntityChanged(ctx, t, ids[0], ids[1:]...)
}

func (t *transaction) scrubKeptVC(ctx context.Context, id uuid.UUID) error {
	rows, err := t.q.ReadVCParkingState(ctx, sqlc.ReadVCParkingStateParams{Actors: []uuid.UUID{id}, Kept: true})
	if err := lifecycleRowsChanged(int64(len(rows)), 1, err); err != nil {
		return err
	}
	personas, err := t.retireVCKnowledge(ctx, rows, true)
	if err != nil {
		return err
	}
	return t.q.DeleteParkedVCPersonas(ctx, personas)
}

// The selected knowledge source may belong to a different owner. Only owned roots are retired.
func (t *transaction) retireVCKnowledge(ctx context.Context, rows []sqlc.ReadVCParkingStateRow, kept bool) ([]uuid.UUID, error) {
	roots, personas := make([]uuid.UUID, 0, len(rows)), make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		persona := row.AiPersonaID
		if kept {
			var data struct {
				Persona *uuid.UUID `json:"ai_persona_id"`
			}
			if err := json.Unmarshal(row.Retained, &data); err != nil {
				return nil, err
			}
			persona = data.Persona
		}
		if persona != nil {
			personas = append(personas, *persona)
		}
		if row.KnowledgeRoot != nil {
			roots = append(roots, *row.KnowledgeRoot)
		}
	}
	return personas, app.RetireOwnedContent(ctx, t, roots...)
}
