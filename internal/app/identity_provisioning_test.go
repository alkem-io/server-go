package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type provisionFixture struct {
	t          *testing.T
	match      IdentityProvisionMatch
	retryMatch *IdentityProvisionMatch
	actor      uuid.UUID
	author     uuid.UUID
	observed   []identity.Identity
	reads      int
	absent     bool
	planned    []string
	staged     []string
	commits    []string
	writeErr   error
}

func (f *provisionFixture) Identity(_ context.Context, id uuid.UUID) (*identity.Identity, error) {
	f.t.Helper()
	if f.absent {
		return nil, domain.ErrNotFound
	}
	require.Less(f.t, f.reads, len(f.observed))
	observed := &f.observed[f.reads]
	f.reads++
	require.Equal(f.t, id, observed.ID)
	return observed, nil
}

func (f *provisionFixture) WithIdentityProvision(ctx context.Context, fn func(context.Context, IdentityProvisionTx) error) error {
	f.staged = nil
	if err := fn(ctx, f); err != nil {
		return err
	}
	f.commits = append(f.commits, f.staged...)
	return nil
}

func (f *provisionFixture) IdentityMatch(_ context.Context, external uuid.UUID, email string) (IdentityProvisionMatch, error) {
	require.Equal(f.t, f.observed[f.reads-1].ID, external)
	if f.match.UserID != nil {
		f.actor = *f.match.UserID
	}
	f.planned = append(f.planned, email)
	return f.match, nil
}

func (f *provisionFixture) User(_ context.Context, actor, account, author uuid.UUID, user NewUser) error {
	require.Equal(f.t, f.author, author)
	require.NotEqual(f.t, uuid.Nil, actor)
	require.NotEqual(f.t, uuid.Nil, account)
	f.actor = actor
	require.Equal(f.t, f.planned[len(f.planned)-1], user.Email)
	require.Equal(f.t, "Verified Person", user.Profile.Name)
	f.staged = append(f.staged, "user")
	return nil
}

func (f *provisionFixture) AssistantDefaults(_ context.Context, actor uuid.UUID) error {
	require.Equal(f.t, f.actor, actor)
	f.staged = append(f.staged, "assistant defaults")
	return nil
}

func (f *provisionFixture) BindIdentity(_ context.Context, actor, external uuid.UUID) error {
	require.Equal(f.t, f.actor, actor)
	require.Equal(f.t, f.observed[f.reads-1].ID, external)
	if f.retryMatch != nil {
		f.match = *f.retryMatch
		f.retryMatch = nil
		return ErrIdentityProvisionRetry
	}
	f.staged = append(f.staged, "binding")
	return nil
}

func (f *provisionFixture) ProjectRegistration(_ context.Context, actor uuid.UUID, observed *identity.Identity, initial bool) error {
	require.Equal(f.t, f.actor, actor)
	require.Equal(f.t, f.observed[f.reads-1], *observed)
	f.staged = append(f.staged, map[bool]string{true: "initial projection", false: "verified projection"}[initial])
	return nil
}

func (f *provisionFixture) AppendAudit(_ context.Context, author uuid.UUID, entry *audit.Write) error {
	require.Equal(f.t, f.author, author)
	require.Equal(f.t, audit.CategoryIdentityProvisioning, entry.Category)
	require.Equal(f.t, "provision", entry.Action)
	require.Equal(f.t, f.actor, *entry.SubjectID)
	f.staged = append(f.staged, string(entry.Outcome))
	return nil
}

func (f *provisionFixture) Enqueue(_ context.Context, events []kind.OutboxEvent) error {
	require.Len(f.t, events, 1)
	require.Equal(f.t, "identity.registered.v1", events[0].Kind)
	require.Equal(f.t, f.actor, events[0].AggregateID)
	require.JSONEq(f.t, `{"refs":{"actors":["`+f.actor.String()+`"],"subjects":[]},"actor_facts":{}}`, string(events[0].Payload))
	f.staged = append(f.staged, "registration fact")
	return f.writeErr
}

func TestIdentityProvisioningWritesTheFactOnlyWithANewActor(t *testing.T) {
	actor, external := uuid.New(), uuid.New()
	unbound := IdentityProvisionMatch{UserID: &actor, UserStatus: "active"}
	bound := IdentityProvisionMatch{BindingState: "bound", UserID: &actor, UserStatus: "active"}
	conflict := IdentityProvisionMatch{UserID: &actor, UserStatus: "active", HasLiveBinding: true}
	for _, tc := range []struct {
		name       string
		match      IdentityProvisionMatch
		verified   bool
		credential string
		writeErr   error
		operations []string
	}{
		{"verified sign-up", IdentityProvisionMatch{}, true, "password", nil, []string{"user", "assistant defaults", "binding", "verified projection", "created", "registration fact"}},
		{"unverified sign-up", IdentityProvisionMatch{}, false, "password", nil, nil},
		{"unverified passkey sign-up", IdentityProvisionMatch{}, false, "passkey", nil, nil},
		{"social sign-up", IdentityProvisionMatch{}, false, "oidc", nil, []string{"user", "assistant defaults", "binding", "initial projection", "created", "registration fact"}},
		{"verified link", unbound, true, "password", nil, []string{"binding", "initial projection", "linked"}},
		{"unverified link", unbound, false, "password", nil, nil},
		{"same binding", bound, true, "password", nil, nil},
		{"different binding", conflict, true, "password", ErrIdentityProvisionConflict, nil},
		{"failed fact rolls back", IdentityProvisionMatch{}, true, "password", domain.ErrKindUnbound, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := identity.Identity{ID: external, State: "active", Email: "person@example.test", FirstName: "Verified", LastName: "Person",
				EmailVerified: tc.verified, CredentialTypes: []string{tc.credential}}
			fixture := &provisionFixture{t: t, author: uuid.New(), match: tc.match, observed: []identity.Identity{observed}, writeErr: tc.writeErr}
			service := IdentityProvisioner{Repository: fixture, Provider: fixture, Timeout: time.Second, CoreServiceActor: fixture.author}
			ctx := t.Context()
			err := service.Provision(ctx, external)
			require.True(t, errors.Is(err, tc.writeErr), "unexpected error %v", err)
			require.Equal(t, []string{observed.Email}, fixture.planned)
			require.Equal(t, 1, fixture.reads)
			require.Equal(t, tc.operations, fixture.commits)
		})
	}
}

func TestIdentityProvisioningResolvesAnExistingBindingAfterInsertConflict(t *testing.T) {
	observed := identity.Identity{ID: uuid.New(), State: "active", Email: "person@example.test", FirstName: "Verified", LastName: "Person", EmailVerified: true}
	actor := uuid.New()
	fixture := &provisionFixture{t: t, author: uuid.New(),
		retryMatch: &IdentityProvisionMatch{BindingState: "bound", UserID: &actor, UserStatus: "active"},
		observed:   []identity.Identity{observed, observed}}
	service := IdentityProvisioner{Repository: fixture, Provider: fixture, Timeout: time.Second, CoreServiceActor: fixture.author}
	ctx := t.Context()
	require.NoError(t, service.Provision(ctx, observed.ID))
	require.Equal(t, []string{observed.Email, observed.Email}, fixture.planned)
	require.Empty(t, fixture.commits)
}

func TestIdentityProvisioningAllowsProviderAbsence(t *testing.T) {
	fixture := &provisionFixture{t: t, author: uuid.New(), absent: true}
	service := IdentityProvisioner{Repository: fixture, Provider: fixture, Timeout: time.Second, CoreServiceActor: fixture.author}
	require.NoError(t, service.Provision(t.Context(), uuid.New()))
	require.Empty(t, fixture.planned)
	require.Empty(t, fixture.commits)
}
