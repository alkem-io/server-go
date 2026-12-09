package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type templateUseRepository struct{ t *transaction }

func (t *transaction) TemplateUse() app.TemplateUseRepository {
	return &templateUseRepository{t: t}
}

func (r *templateUseRepository) State(ctx context.Context, _, id uuid.UUID) (app.TemplateUseState, error) {
	row, err := r.t.q.TemplateUseState(ctx, id)
	if err != nil {
		return app.TemplateUseState{}, mapErr(err)
	}
	var settings struct{ Level *int32 }
	if err := json.Unmarshal(row.Settings, &settings); err != nil {
		return app.TemplateUseState{}, fmt.Errorf("template settings: %w: %w", domain.ErrInvalid, err)
	}
	return app.TemplateUseState{Kind: app.AuthorizationEntityKind(row.Kind), Readable: row.Readable, Ready: row.Ready, CapturedAt: row.CapturedAt, Level: settings.Level}, nil
}

func (r *templateUseRepository) Default(ctx context.Context, owner uuid.UUID, slot string, stage *uuid.UUID) (app.TemplateDefaultSelection, error) {
	row, err := r.t.q.ResolveTemplateUseDefault(ctx, sqlc.ResolveTemplateUseDefaultParams{Owner: owner, Slot: slot, Stage: stage})
	return app.TemplateDefaultSelection{Slot: row.Slot, Template: row.TemplateID}, mapErr(err)
}
