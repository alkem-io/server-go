package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ActorMayActAs(ctx context.Context, requester, effective uuid.UUID) (app.ActingIdentity, error) {
	actor := app.ActorFrom(ctx)
	if requester == uuid.Nil || effective == uuid.Nil || actor.Requester != requester || actor.Effective != requester || s.view != nil || ctx.Value(readScopeKey{}) != nil {
		return app.ActingIdentity{}, app.ErrActorUnbound
	}
	// Candidate binding is local to this admission transaction. The caller
	// publishes it only after admission; no existing bound View is rebound.
	actor.Effective = effective
	candidate := app.WithActor(ctx, actor)
	return readValue(candidate, s, func(ctx context.Context, bound *BoundStore) (app.ActingIdentity, error) {
		row, err := bound.q.ActingSubjectAttribution(ctx, sqlc.ActingSubjectAttributionParams{Requester: requester, Effective: effective})
		if err != nil {
			return app.ActingIdentity{}, actingAdmissionError(mapErr(err))
		}
		return app.ActingIdentity{Requester: requester, Effective: effective, ViaGrant: row.ViaGrant, RevealPerformer: row.RevealPerformer}, nil
	})
}

// actingAdmissionError refuses alike an actor the requester may not act for and one that is not a declared live actor
// (AKZ01 can only name the candidate here, the requester being admitted already), so consumers neither disclose
// existence nor answer 500 for an unknown subject.
func actingAdmissionError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "42501" && pgErr.Detail == "authz_acting_admission_denied" || pgErr.Code == "AKZ01") {
		return fmt.Errorf("%w: %w", domain.ErrForbidden, err)
	}
	return err
}
