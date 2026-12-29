package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/identity"
)

type identityProvisionTx struct {
	*graphCreationTx
}

func (s *Store) WithIdentityProvision(ctx context.Context, fn func(context.Context, app.IdentityProvisionTx) error) error {
	err := s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		return fn(ctx, &identityProvisionTx{&graphCreationTx{&transaction{BoundStore: s.BindView(view)}}})
	})
	// Only the same identity provisioned twice at once collides here: a minted handle is minted again on a concurrent
	// commit (create_entity_with_profile), so two people with the same name never do.
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "user_email_key" {
		return app.ErrIdentityProvisionRetry
	}
	return mapErr(err)
}

func (t *identityProvisionTx) IdentityMatch(ctx context.Context, external uuid.UUID, email string) (app.IdentityProvisionMatch, error) {
	row, err := t.q.IdentityProvisionMatch(ctx, sqlc.IdentityProvisionMatchParams{External: external, Email: email})
	return app.IdentityProvisionMatch{
		BindingState: row.BindingState, UserID: row.UserID, UserStatus: row.UserStatus,
		Authoring: row.Authoring, HasLiveBinding: row.HasLiveBinding,
	}, err
}

func (t *identityProvisionTx) BindIdentity(ctx context.Context, actor, external uuid.UUID) error {
	_, err := t.q.BindCapturedIdentity(ctx, sqlc.BindCapturedIdentityParams{ActorID: actor, ExternalID: external})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrIdentityProvisionRetry
	}
	return err
}

func (t *identityProvisionTx) ProjectRegistration(ctx context.Context, actor uuid.UUID, observed *identity.Identity, initial bool) error {
	reader := &identityProjectionTx{transaction: t.transaction, subject: actor}
	projection, err := reader.IdentityProjection(ctx)
	if err != nil {
		return err
	}
	capture := &identityCaptureTx{store: t.BoundStore, projection: projection, live: true,
		binding: app.IdentityCaptureBinding{ActorID: actor, IdentityID: observed.ID, State: "bound", EntityType: "user"}}
	var hint *app.IdentityCaptureHint // an initial projection is the walk's; a sign-up created by its verification is not
	if !initial {
		hint = &app.IdentityCaptureHint{IdentityID: observed.ID}
	}
	return capture.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, hint)
}

func (t *identityProvisionTx) AppendAudit(ctx context.Context, author uuid.UUID, entry *audit.Write) error {
	return appendAudit(ctx, t.q, entry, app.ActingIdentity{Requester: author, Effective: author})
}
