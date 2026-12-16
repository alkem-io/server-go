package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func TestV01AccessCannotOverrideBoundEffectiveActor(t *testing.T) {
	t.Parallel()
	actor, target := uuid.New(), uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	// No source is available: identity rejection must precede acquisition.
	repository := &credentialRepo{s: &Store{}}
	for _, other := range []uuid.UUID{uuid.Nil, uuid.New()} {
		if _, err := repository.Decide(ctx, other, []uuid.UUID{target}, []credential.Privilege{credential.PrivilegeRead(), credential.PrivilegeUpdate()}); !errors.Is(err, app.ErrActorUnbound) {
			t.Fatalf("decision accepted subject override: %v", err)
		}
		if _, err := repository.HasPrivilege(ctx, other, target, "READ"); !errors.Is(err, app.ErrActorUnbound) {
			t.Fatalf("single demand accepted subject override: %v", err)
		}
	}
}

func TestV01IdentityAdmissionCannotRebindExistingScope(t *testing.T) {
	t.Parallel()
	requester, candidate := uuid.New(), uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: requester, Effective: requester})
	cases := []struct {
		name  string
		bind  func(context.Context) context.Context
		store *Store
	}{
		{"view", func(ctx context.Context) context.Context { return ctx }, &Store{view: &scope.View{}}},
		{"read scope", func(ctx context.Context) context.Context { return context.WithValue(ctx, readScopeKey{}, readScope{}) }, &Store{}},
		{"foreign requester", func(ctx context.Context) context.Context {
			return app.WithActor(ctx, app.ActorContext{Requester: candidate, Effective: candidate})
		}, &Store{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := tc.store.ActorMayActAs(tc.bind(ctx), requester, candidate)
			if identity != (app.ActingIdentity{}) || !errors.Is(err, app.ErrActorUnbound) {
				t.Fatalf("candidate admission escaped existing binding: identity=%+v error=%v", identity, err)
			}
		})
	}
}

func TestV01ActingAdmissionKeepsInstallationAndBindingErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code, detail string
		forbidden    bool
	}{
		{"42501", "authz_acting_admission_denied", true},
		{"42501", "", false},
		{"AKZ01", "", true}, // "authorization requires a declared evaluated actor": the candidate is not one, answered as not permitted
		{"0A000", "", false},
	} {
		cause := &pgconn.PgError{Code: tc.code, Detail: tc.detail}
		err := actingAdmissionError(cause)
		if errors.Is(err, domain.ErrForbidden) != tc.forbidden || !errors.Is(err, cause) {
			t.Fatalf("admission error lost its class or cause: %s %q: %v", tc.code, tc.detail, err)
		}
	}
}
