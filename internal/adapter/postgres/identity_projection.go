package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

type identityProjectionTx struct {
	*transaction
	subject uuid.UUID
}

func (s *Store) WithIdentityRead(ctx context.Context, subject uuid.UUID, fn func(context.Context, app.IdentityProjectionTx) error) error {
	return s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		return fn(ctx, &identityProjectionTx{transaction: &transaction{BoundStore: bound}, subject: subject})
	})
}

func (s *Store) WithIdentityWrite(ctx context.Context, subject uuid.UUID, fn func(context.Context, app.IdentityProjectionTx) error) error {
	return mapErr(s.inTx(ctx, s.source, func(ctx context.Context, view *pgscope.View) error {
		scoped := &transaction{BoundStore: s.BindView(view)}
		return fn(ctx, &identityProjectionTx{transaction: scoped, subject: subject})
	}))
}

func (t *identityProjectionTx) IdentityID(ctx context.Context) (uuid.UUID, error) {
	id, err := t.q.IdentityID(ctx, t.subject)
	return id, mapErr(err)
}

func (t *identityProjectionTx) IdentityProjection(ctx context.Context) (app.IdentityProjection, error) {
	row, err := t.q.IdentityProjection(ctx, t.subject)
	if err != nil {
		return app.IdentityProjection{}, mapErr(err)
	}
	identityID, err := uuid.Parse(row.ExternalID)
	if err != nil {
		return app.IdentityProjection{}, fmt.Errorf("invalid Kratos binding: %w", err)
	}
	result := app.IdentityProjection{ActorID: row.ID, IdentityID: identityID, Email: row.Email, EmailVerified: row.EmailVerified, Terms: row.Terms}
	if row.PasswordCredentialUpdatedAt.Valid {
		result.PasswordCredentialUpdatedAt = &row.PasswordCredentialUpdatedAt.Time
	}
	return result, nil
}

func (t *identityProjectionTx) UpdateIdentityProjection(ctx context.Context, value app.IdentityProjection) error {
	credential := pgtype.Timestamp{}
	if value.PasswordCredentialUpdatedAt != nil {
		credential.Time = *value.PasswordCredentialUpdatedAt
		credential.Valid = true
	}
	return mapErr(t.q.UpdateIdentityProjection(ctx, sqlc.UpdateIdentityProjectionParams{ID: t.subject, Email: value.Email, EmailVerified: value.EmailVerified, Terms: value.Terms, PasswordCredentialUpdatedAt: credential}))
}
