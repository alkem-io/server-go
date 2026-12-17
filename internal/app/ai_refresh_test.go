package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type refreshRepository struct {
	CreationTx
	agent, source         uuid.UUID
	persona               AgentPersona
	sourceType            entity.Type
	managerErr, sourceErr error
	audienceVersion       string
	queued                int
	held                  bool
	calls                 []string
}

func (r *refreshRepository) WithCreation(ctx context.Context, fn func(context.Context, CreationTx) error) error {
	r.held = true
	defer func() { r.held = false }()
	return fn(ctx, r)
}

type refreshAuthorization struct {
	PostCreationRepository
	repo *refreshRepository
}
type refreshEntities struct {
	entity.Repository
	repo *refreshRepository
}

func (r *refreshRepository) PostCreation() PostCreationRepository {
	return refreshAuthorization{repo: r}
}
func (r *refreshRepository) Entities() entity.Repository { return refreshEntities{repo: r} }
func (auth refreshAuthorization) EvaluateAuthorization(_ context.Context, demands []AuthorizationDemand, _ bool) ([]AuthorizationDecision, error) {
	r := auth.repo
	label, err := "manager", r.managerErr
	if demands[0].Target != r.agent {
		label, err = "source", r.sourceErr
	}
	r.calls = append(r.calls, label)
	if err != nil {
		return nil, err
	}
	decisions := make([]AuthorizationDecision, len(demands))
	for i, d := range demands {
		decisions[i] = AuthorizationDecision{Target: d.Target, Privilege: d.Privilege, Allowed: true}
	}
	return decisions, nil
}
func (entities refreshEntities) FindByID(_ context.Context, id uuid.UUID) (*entity.Entity, error) {
	r := entities.repo
	return &entity.Entity{ID: id, Type: r.sourceType, ParentID: r.agent}, nil
}
func (r *refreshRepository) ReadAgentPersona(context.Context, uuid.UUID) (AgentPersona, error) {
	r.calls = append(r.calls, "persona")
	return r.persona, nil
}
func (r *refreshRepository) QueueAgentKnowledge(_ context.Context, _ uuid.UUID, _ VCIngestionJob) error {
	r.calls = append(r.calls, "queue")
	r.queued++
	return nil
}

type refreshPostReader struct {
	repo   *refreshRepository
	t      *testing.T
	err    error
	change func()
	reads  int
}

func (r *refreshPostReader) WithReadScope(ctx context.Context, fn func(context.Context) error) error {
	require.False(r.t, r.repo.held, "public read must not acquire a connection while the manager transaction holds one")
	return fn(ctx)
}
func (r *refreshPostReader) ReadPosts(ctx context.Context, actor uuid.UUID, requests []PostReadRequest) ([]PostPage, error) {
	r.reads++
	r.repo.calls = append(r.repo.calls, "public")
	require.Equal(r.t, ActorContext{Requester: entity.AnonymousActorID, Effective: entity.AnonymousActorID, Anonymous: true}, ActorFrom(ctx))
	require.Equal(r.t, entity.AnonymousActorID, actor)
	require.Len(r.t, requests, 1)
	req := requests[0]
	require.Equal(r.t, PostFilter{Parent: &r.repo.source, Order: "MANUAL"}, req.PostFilter)
	require.Equal(r.t, 1, req.First)
	require.Equal(r.t, PostReadFields{ParentOnly: true, Selected: []string{}}, req.Fields)
	err := r.err
	if r.change != nil {
		r.change()
	}
	return []PostPage{{Key: req.Key, Parent: req.Parent, Readable: true}}, err
}

func TestVCKnowledgeRefreshPublicAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, engine                              string
		sourceType                                entity.Type
		managerErr, sourceErr, publicErr, wantErr error
		wantCalls                                 []string
		queued                                    int
		missingPosts, changed                     bool
		revokeManager, revokeSource               bool
	}{
		{name: "restricted managed space", publicErr: fmt.Errorf("parent: %w", domain.ErrForbidden), wantErr: domain.ErrInvalid, wantCalls: []string{"manager", "persona", "source", "public"}},
		{name: "missing public space", publicErr: domain.ErrNotFound, wantErr: domain.ErrInvalid, wantCalls: []string{"manager", "persona", "source", "public"}},
		{name: "public empty space", queued: 1, wantCalls: []string{"manager", "persona", "source", "public", "manager", "persona", "source", "queue"}},
		{name: "public dependency failure", publicErr: domain.ErrUnavailable, wantErr: domain.ErrUnavailable, wantCalls: []string{"manager", "persona", "source", "public"}},
		{name: "missing reader", missingPosts: true, wantErr: domain.ErrUnavailable, wantCalls: []string{"manager", "persona", "source"}},
		{name: "unauthorized", managerErr: domain.ErrNotFound, wantErr: domain.ErrNotFound, wantCalls: []string{"manager"}},
		{name: "manager without update", managerErr: domain.ErrForbidden, wantErr: domain.ErrForbidden, wantCalls: []string{"manager"}},
		{name: "source inaccessible", sourceErr: domain.ErrNotFound, wantErr: domain.ErrNotFound, wantCalls: []string{"manager", "persona", "source"}},
		{name: "management revoked during public read", revokeManager: true, wantErr: domain.ErrForbidden, wantCalls: []string{"manager", "persona", "source", "public", "manager"}},
		{name: "source read revoked during public read", revokeSource: true, wantErr: domain.ErrNotFound, wantCalls: []string{"manager", "persona", "source", "public", "manager", "persona", "source"}},
		{name: "owned source", sourceType: entity.TypeKnowledgeBase, queued: 1, wantCalls: []string{"manager", "persona", "source", "queue"}},
		{name: "guidance saved private space", engine: "guidance", publicErr: domain.ErrForbidden, queued: 1, wantCalls: []string{"manager", "persona", "queue"}},
		{name: "selection changed during public read", changed: true, wantErr: domain.ErrConflict, wantCalls: []string{"manager", "persona", "source", "public", "manager", "persona", "source"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &refreshRepository{agent: uuid.New(), source: uuid.New(), sourceType: tc.sourceType, managerErr: tc.managerErr, sourceErr: tc.sourceErr}
			if r.sourceType == "" {
				r.sourceType = entity.TypeSpace
			}
			r.persona = AgentPersona{ID: uuid.New(), Kind: "vc", Engine: tc.engine, Knowledge: &r.source}
			if r.persona.Engine == "" {
				r.persona.Engine = "expert"
			}
			posts := &refreshPostReader{repo: r, t: t, err: tc.publicErr}
			posts.change = func() {
				if tc.changed {
					r.persona.Knowledge = new(uuid.New())
				}
				if tc.revokeManager {
					r.managerErr = domain.ErrForbidden
				}
				if tc.revokeSource {
					r.sourceErr = domain.ErrNotFound
				}
			}
			s := Creation{Repo: r, Posts: &PostService{Repository: posts}}
			if tc.missingPosts {
				s.Posts = nil
			}
			caller := ActorContext{Requester: uuid.New(), Effective: uuid.New(), KratosID: uuid.New(), Authentication: SessionInfo{Authenticated: true}}
			err := s.UpdateContributor(WithActor(t.Context(), caller), AgentWrite{ID: r.agent, RefreshKnowledge: true})
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if errors.Is(tc.wantErr, domain.ErrInvalid) {
				var validation *ValidationError
				require.ErrorAs(t, err, &validation)
				require.Equal(t, "KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED", validation.Code)
				require.Equal(t, "Choose a public space or write knowledge for this contributor.", validation.Message)
			} else {
				var validation *ValidationError
				require.False(t, errors.As(err, &validation))
			}
			require.Equal(t, tc.queued, r.queued)
			require.Equal(t, tc.wantCalls, r.calls)
		})
	}
}

func (r *refreshRepository) ReadKnowledgeAudienceVersion(context.Context, uuid.UUID) (string, error) {
	return r.audienceVersion, nil
}

func (r *refreshRepository) LockKnowledgeAudienceVersion(context.Context, uuid.UUID) (string, error) {
	return r.audienceVersion, nil
}

func TestVCKnowledgeRefreshAudienceChangedAfterPublicRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		retryErr      error
		keepsChanging bool
		wantErr       error
		queued        int
	}{
		{name: "became restricted", retryErr: domain.ErrForbidden, wantErr: domain.ErrInvalid},
		{name: "still publicly readable", queued: 1},
		{name: "retry dependency failure", retryErr: domain.ErrUnavailable, wantErr: domain.ErrUnavailable},
		{name: "audience keeps changing", keepsChanging: true, wantErr: domain.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &refreshRepository{agent: uuid.New(), source: uuid.New(), sourceType: entity.TypeSpace, audienceVersion: "before"}
			r.persona = AgentPersona{ID: uuid.New(), Kind: "vc", Engine: "expert", Knowledge: &r.source}
			posts := &refreshPostReader{repo: r, t: t}
			reads := 0
			posts.change = func() {
				reads++
				r.audienceVersion = fmt.Sprint(reads)
				if !tc.keepsChanging {
					posts.change = nil
				}
				posts.err = tc.retryErr
			}
			s := Creation{Repo: r, Posts: &PostService{Repository: posts}}
			err := s.UpdateContributor(t.Context(), AgentWrite{ID: r.agent, RefreshKnowledge: true})
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if errors.Is(tc.wantErr, domain.ErrInvalid) {
				var validation *ValidationError
				require.ErrorAs(t, err, &validation)
				require.Equal(t, "KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED", validation.Code)
			}
			require.Equal(t, tc.queued, r.queued)
			require.Equal(t, 2, posts.reads, "retry must obtain a fresh anonymous verdict and stay bounded")
		})
	}
}
