package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/session"
)

type IdentityLookups struct {
	queries scope.IdentityQueries
	store   *Store
}

func NewIdentityLookups(queries scope.IdentityQueries, store *Store) *IdentityLookups {
	return &IdentityLookups{queries: queries, store: store}
}

func (r *IdentityLookups) SessionPolicy(context.Context) (session.Policy, error) {
	policy := r.store.deployment.Identity
	return session.Policy{GuestIdleTTL: policy.GuestSession.Idle, GuestAbsoluteTTL: policy.GuestSession.Absolute, Freshness: policy.SessionFreshness}, nil
}

func (r *IdentityLookups) LinkedActor(ctx context.Context, authenticationID uuid.UUID) (app.LinkedIdentity, error) {
	ctx, cancel := r.store.identityReadContext(ctx)
	defer cancel()
	row, err := r.store.source.Unbound().LinkedActor(ctx, authenticationID)
	return app.LinkedIdentity{Actor: row.ActorID, Email: row.Email, EmailVerified: row.EmailVerified}, mapErr(err)
}

func (r *IdentityLookups) FindByEmail(ctx context.Context, email string) (*user.User, error) {
	row, err := r.queries.LookupUserByEmail(ctx, email)
	if err != nil {
		return nil, mapErr(err)
	}
	return identityUser(row), nil
}

func (r *IdentityLookups) FindByKratosID(ctx context.Context, kratosID uuid.UUID) (*user.User, error) {
	row, err := r.queries.LookupUserByKratosID(ctx, kratosID)
	if err != nil {
		return nil, mapErr(err)
	}
	return identityUser(row), nil
}

func (s *Store) identityReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.transactionBound > 0 {
		return context.WithTimeout(ctx, s.transactionBound)
	}
	return ctx, func() {}
}

func identityUser(row scope.IdentityLookupRow) *user.User {
	result := &user.User{ID: row.ID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName, Phone: row.Phone, Language: row.Language, Status: row.Status}
	if row.HasKratosIdentity {
		result.KratosIdentityID = &row.KratosIdentityID
	}
	return result
}
