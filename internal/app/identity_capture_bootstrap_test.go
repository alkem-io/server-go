package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type bootstrapSource struct {
	IdentityCaptureSource
	generations []time.Time
	checks      int
}

func (s *bootstrapSource) Check(context.Context) (time.Time, error) {
	i := min(s.checks, len(s.generations)-1)
	s.checks++
	return s.generations[i], nil
}

type bootstrapRepo struct {
	IdentityCaptureRepository
	bindings     []IdentityCaptureBinding
	tx           *bootstrapTx
	bound        bool
	completed    *time.Time
	written      *time.Time
	reconcileErr error
}

func (r *bootstrapRepo) IdentityCaptureBootstrap(context.Context) (*time.Time, error) {
	return r.completed, nil
}
func (r *bootstrapRepo) IdentityCaptureBindings(context.Context) ([]IdentityCaptureBinding, error) {
	return r.bindings, nil
}
func (r *bootstrapRepo) IdentityCaptureBinding(_ context.Context, external uuid.UUID) (IdentityCaptureBinding, error) {
	if r.tx.binding.IdentityID == external {
		return r.tx.binding, nil
	}
	return IdentityCaptureBinding{}, domain.ErrNotFound
}
func (r *bootstrapRepo) WithIdentityCaptureWrite(ctx context.Context, _ uuid.UUID, fn func(context.Context, IdentityCaptureTx) error) error {
	r.bound = true
	defer func() { r.bound = false }()
	return fn(ctx, r.tx)
}
func (r *bootstrapRepo) CompleteIdentityCaptureBootstrap(_ context.Context, walked, observed time.Time, _ uuid.UUID) error {
	if !walked.Equal(observed) {
		return domain.ErrConflict
	}
	r.written = &walked
	return nil
}

type bootstrapTx struct {
	IdentityCaptureTx
	IdentityProjectionTx
	repo       *bootstrapRepo
	binding    IdentityCaptureBinding
	projection IdentityProjection
	facts      []kind.OutboxEvent
	projects   int
	reconciled *bool
}

func (t *bootstrapTx) CaptureBinding(context.Context) (IdentityCaptureBinding, error) {
	return t.binding, nil
}
func (t *bootstrapTx) ReconcileIdentityBinding(_ context.Context, present bool, _ uuid.UUID) error {
	if t.repo.reconcileErr != nil {
		return t.repo.reconcileErr
	}
	t.reconciled = &present
	return nil
}
func (t *bootstrapTx) RetireIdentityBinding(context.Context) error {
	t.binding.State = "deleted"
	return nil
}
func (t *bootstrapTx) ApplyCapturedLifecycle(context.Context, IdentityCaptureHint, string, uuid.UUID) error {
	return errors.New("unexpected lifecycle transition during bootstrap")
}
func (t *bootstrapTx) ProjectIdentity(ctx context.Context, read func(context.Context) (*identity.Identity, error), hint *IdentityCaptureHint) error {
	t.projects++
	return (IdentityProjector{}).ProjectLocked(ctx, t, read, hint == nil)
}
func (t *bootstrapTx) IdentityProjection(context.Context) (IdentityProjection, error) {
	return t.projection, nil
}
func (t *bootstrapTx) UpdateIdentityProjection(_ context.Context, next IdentityProjection) error {
	t.projection = next
	return nil
}
func (t *bootstrapTx) Enqueue(_ context.Context, events []kind.OutboxEvent) error {
	t.facts = append(t.facts, events...)
	return nil
}

type bootstrapProvider struct {
	IdentityCaptureProvider
	t          *testing.T
	repo       *bootstrapRepo
	pages      map[string]identity.Page
	observed   []*identity.Identity
	readErr    error
	reads      int
	boundReads int
}

func (p *bootstrapProvider) Identities(ctx context.Context, token string) (identity.Page, error) {
	require.Equal(p.t, uuid.Nil, ActorFrom(ctx).Effective)
	return p.pages[token], nil
}
func (p *bootstrapProvider) Identity(ctx context.Context, _ uuid.UUID) (*identity.Identity, error) {
	require.Equal(p.t, uuid.Nil, ActorFrom(ctx).Effective)
	if p.repo.bound {
		p.boundReads++
	}
	i := min(p.reads, len(p.observed)-1)
	p.reads++
	if p.readErr != nil {
		return nil, p.readErr
	}
	return p.observed[i], nil
}

func newBootstrap(t *testing.T) (*IdentityCaptureService, *bootstrapRepo, *bootstrapProvider, *bootstrapSource) {
	t.Helper()
	actor, external := uuid.New(), uuid.New()
	initial := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	source := &bootstrapSource{generations: []time.Time{initial}}
	repo := &bootstrapRepo{bindings: []IdentityCaptureBinding{{ActorID: actor, IdentityID: external, State: "bound", EntityType: "user"}}}
	repo.tx = &bootstrapTx{repo: repo, binding: repo.bindings[0], projection: IdentityProjection{ActorID: actor, IdentityID: external, Email: "old@example.test"}}
	provider := &bootstrapProvider{t: t, repo: repo, pages: map[string]identity.Page{"": {IDs: []uuid.UUID{external}}}, observed: []*identity.Identity{{ID: external, Email: "next@example.test", State: "active"}}}
	return &IdentityCaptureService{Source: source, Repository: repo, Identities: provider, Logger: zap.NewNop()}, repo, provider, source
}

func TestIdentityCaptureBootstrapRequiresItsDependencies(t *testing.T) {
	service, repo, provider, source := newBootstrap(t)
	service.Source = nil
	require.ErrorIs(t, service.Bootstrap(t.Context()), domain.ErrInvalid)
	require.Zero(t, source.checks)
	require.Zero(t, provider.reads)
	require.Nil(t, repo.written)
}

func TestIdentityCaptureBootstrapUsesOneWriteTransactionAndNoHistoricalFacts(t *testing.T) {
	service, repo, provider, source := newBootstrap(t)
	fresh := *provider.observed[0]
	fresh.EmailVerified, fresh.Terms = true, new(true)
	cursor := source.generations[0].Add(time.Hour)
	fresh.PasswordCredentialUpdatedAt = &cursor
	provider.observed = []*identity.Identity{&fresh}
	require.NoError(t, service.Bootstrap(t.Context()))
	require.Equal(t, 1, provider.reads)
	require.Equal(t, 1, provider.boundReads)
	require.True(t, repo.tx.projection.EmailVerified)
	require.True(t, repo.tx.projection.Terms)
	require.Equal(t, cursor, *repo.tx.projection.PasswordCredentialUpdatedAt)
	require.Empty(t, repo.tx.facts)
	require.Equal(t, source.generations[0], *repo.written)
	require.Equal(t, 2, source.checks)
}

func TestIdentityCaptureBootstrap404OnlyUnconfirmsAndDoesNotHideWriteFailure(t *testing.T) {
	for _, writeErr := range []error{nil, domain.ErrNotFound, errors.New("audit unavailable")} {
		service, repo, provider, _ := newBootstrap(t)
		provider.readErr = domain.ErrNotFound
		repo.reconcileErr = writeErr
		err := service.Bootstrap(t.Context())
		if writeErr != nil {
			require.ErrorIs(t, err, writeErr)
			require.Nil(t, repo.written)
			continue
		}
		require.NoError(t, err)
		require.NotNil(t, repo.tx.reconciled)
		require.False(t, *repo.tx.reconciled)
		require.Equal(t, "old@example.test", repo.tx.projection.Email)
		require.Empty(t, repo.tx.facts)
		require.NotNil(t, repo.written)
	}
}

func TestIdentityCaptureBootstrapLeavesGenerationIncompleteIfRebindingFails(t *testing.T) {
	service, repo, _, _ := newBootstrap(t)
	repo.tx.binding.State = "unconfirmed"
	repo.bindings[0].State = "unconfirmed"
	repo.reconcileErr = domain.ErrConflict
	require.ErrorIs(t, service.Bootstrap(t.Context()), domain.ErrConflict)
	require.Equal(t, "old@example.test", repo.tx.projection.Email)
	require.Nil(t, repo.written)
}

func TestIdentityCaptureBootstrapDoesNotTransitionParkedActors(t *testing.T) {
	for _, state := range []string{"active", "inactive"} {
		service, repo, provider, _ := newBootstrap(t)
		repo.tx.binding.ParkedMode = "kept"
		repo.tx.binding.EntityType = "parked_actor"
		provider.observed[0].State = state
		require.NoError(t, service.Bootstrap(t.Context()))
		require.Zero(t, repo.tx.projects)
		require.Nil(t, repo.tx.reconciled)
		require.Equal(t, "kept", repo.tx.binding.ParkedMode)
		require.Empty(t, repo.tx.facts)
	}
}

func TestIdentityCaptureBootstrapUnionAndGenerationRepair(t *testing.T) {
	service, repo, provider, source := newBootstrap(t)
	unknown := uuid.New()
	observed := identity.Identity{ID: unknown, State: "active", Email: "unknown@example.test", FirstName: "Verified", LastName: "Person", EmailVerified: true}
	registration := &provisionFixture{t: t, author: uuid.New(), observed: []identity.Identity{observed}}
	service.Registration = IdentityProvisioner{Repository: registration, Provider: registration, Timeout: time.Second, CoreServiceActor: registration.author}
	provider.pages = map[string]identity.Page{"": {IDs: []uuid.UUID{unknown}, Next: "two"}, "two": {IDs: []uuid.UUID{unknown}}}
	source.generations = append(source.generations, source.generations[0].Add(time.Second))
	require.ErrorIs(t, service.Bootstrap(t.Context()), domain.ErrConflict)
	require.Equal(t, 1, provider.reads, "known binding absent from listing is read once")
	require.Equal(t, []string{observed.Email}, registration.planned, "the same unbound key on multiple pages provisions once")
	require.Equal(t, []string{"user", "assistant defaults", "binding", "created", "registration fact", "verified projection"}, registration.commits)
	require.True(t, repo.tx.projection.Email == provider.observed[0].Email)
	require.Nil(t, repo.written)
}

func TestIdentityCaptureBootstrapRefusesEmptyOrCyclicListing(t *testing.T) {
	for _, cyclic := range []bool{false, true} {
		service, repo, provider, _ := newBootstrap(t)
		provider.pages = map[string]identity.Page{"": {}}
		if cyclic {
			provider.pages = map[string]identity.Page{"": {Next: "repeat"}, "repeat": {Next: "repeat"}}
		}
		require.Error(t, service.Bootstrap(t.Context()))
		require.Zero(t, provider.reads)
		require.Nil(t, repo.written)
	}
}

func TestIdentityCaptureBootstrapRejectsChangedBindingAndUnknownAuthority(t *testing.T) {
	for _, changedBinding := range []bool{false, true} {
		service, repo, provider, _ := newBootstrap(t)
		if changedBinding {
			repo.tx.binding.ActorID = uuid.New()
		} else {
			provider.observed[0].State = "unknown"
		}
		require.ErrorIs(t, service.Bootstrap(t.Context()), domain.ErrInvalid)
		require.Empty(t, repo.tx.facts)
		require.Nil(t, repo.written)
	}
}
