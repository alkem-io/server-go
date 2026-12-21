package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type credentialRepo struct{ s *Store }

func (s *Store) AdmitActor(ctx context.Context, actorID uuid.UUID, authenticationID *uuid.UUID, covering bool) ([]app.SecondFactorSetting, error) {
	rows, err := s.readAdmission(ctx, &actorID, authenticationID, covering)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || !rows[0].Admitted {
		return nil, domain.ErrNotFound
	}
	if !covering {
		return nil, nil
	}
	return secondFactorSettings(rows), nil
}

// AdmitLinkedActor admits the authentication's linked user in the statement that finds it and returns the user with its
// projected address and whether it is admitted; domain.ErrNotFound when the authentication is linked to none.
func (s *Store) AdmitLinkedActor(ctx context.Context, authenticationID uuid.UUID) (app.LinkedIdentity, bool, error) {
	rows, err := s.readAdmission(ctx, nil, &authenticationID, false)
	if err != nil {
		return app.LinkedIdentity{}, false, err
	}
	if len(rows) == 0 {
		return app.LinkedIdentity{}, false, domain.ErrNotFound
	}
	return app.LinkedIdentity{Actor: rows[0].ActorID, Email: rows[0].Email, EmailVerified: rows[0].EmailVerified}, rows[0].Admitted, nil
}

func (s *Store) readAdmission(ctx context.Context, actorID, authenticationID *uuid.UUID, covering bool) ([]sqlc.ReadActorAdmissionRow, error) {
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	proof := app.ActorFrom(ctx).Authentication
	input := sqlc.ReadActorAdmissionParams{
		ActorID: actorID, PlatformID: entity.PlatformID, VerifyActor: true, ReadRules: covering,
		AuthenticationID: authenticationID, SignedInAt: proof.SignedInAt,
	}
	if issuedAt := cmp.Or(proof.AuthenticatedAt, proof.IssuedAt); issuedAt != nil {
		seconds := issuedAt.Unix()
		input.IssuedAtSeconds = &seconds
	}
	rows, err := s.source.Unbound().ReadActorAdmission(ctx, input)
	if err != nil {
		return nil, mapErr(err)
	}
	return rows, nil
}

func (s *Store) ReadSecondFactorSettings(ctx context.Context, actorID uuid.UUID) ([]app.SecondFactorSetting, error) {
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	rows, err := s.source.Unbound().ReadActorAdmission(ctx, sqlc.ReadActorAdmissionParams{
		ActorID: &actorID, PlatformID: entity.PlatformID, ReadRules: true,
	})
	if err != nil {
		return nil, mapErr(err)
	}
	return secondFactorSettings(rows), nil
}

func secondFactorSettings(rows []sqlc.ReadActorAdmissionRow) []app.SecondFactorSetting {
	settings := make([]app.SecondFactorSetting, 0, len(rows))
	for _, row := range rows {
		if row.HasSetting {
			settings = append(settings, app.SecondFactorSetting{Platform: row.Platform, Value: row.Value, DefaultRequired: row.DefaultRequired})
		}
	}
	return settings
}

// Grant validates the role against credential_allowed_role for the
// resource's entity type (the config table is the single source of truth),
// then inserts. A live duplicate surfaces as domain.ErrConflict; an expired credential is renewed in place.
// Grant is a single INSERT — the credential_allowed_role check is a DB
// trigger now (0050, AKC01 → domain.ErrInvalid), single source of truth.
func (r *credentialRepo) Grant(ctx context.Context, c *credential.Credential) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		row, err := bound.q.GrantCredential(ctx, sqlc.GrantCredentialParams{
			ActorID:    c.ActorID,
			Role:       sqlc.AuthzRelation(c.Role),
			ResourceID: c.ResourceID,
			IssuedBy:   c.IssuedBy,
			GrantedVia: c.GrantedVia,
			ExpiresAt:  c.ExpiresAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("credential already held: %w", domain.ErrConflict)
		}
		if err != nil {
			return mapErr(err)
		}
		c.ID = row.ID
		c.CreatedAt = row.CreatedAt
		var changes adminChanges
		changes.write(ctx, c.ActorID, c.ResourceID, string(c.Role), row.ResourceType)
		return changes.follow(ctx, bound)
	})
}

func (r *credentialRepo) Revoke(ctx context.Context, ids []uuid.UUID, grantedVia *uuid.UUID) ([]uuid.UUID, error) {
	var revoked []uuid.UUID
	err := writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		rows, err := bound.q.RevokeCredentials(ctx, sqlc.RevokeCredentialsParams{Ids: ids, GrantedVia: grantedVia})
		if err != nil {
			return mapErr(err)
		}
		var changes adminChanges
		var actors, resources []uuid.UUID
		var roles []string
		for _, row := range rows {
			if row.OfferTarget != nil {
				bound.recordAccessChange(accessSubtree, *row.OfferTarget)
			}
			bound.recordCredentialLoss(row.ActorID, row.ActorType) // a member's reach extends beyond the offer's target
			revoked = append(revoked, row.ID)
			actors, resources, roles = append(actors, row.ActorID), append(resources, row.ResourceID), append(roles, row.Role)
			if grantedVia != nil && row.Role == string(credential.RoleInviter) && row.ResourceType == "space" {
				changes.pair(row.ActorID, row.ResourceID)
				continue
			}
			changes.write(ctx, row.ActorID, row.ResourceID, row.Role, row.ResourceType)
		}
		if err := changes.follow(ctx, bound); err != nil || grantedVia == nil {
			return err
		}
		_, err = bound.revokeEntryDependents(ctx, actors, resources, roles)
		return err
	})
	return revoked, err
}
