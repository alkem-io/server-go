package app

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

const VCIngestSpaceKind = "ai.ingest.space"
const VCIngestWebsiteKind = "ai.ingest.website"

var errKnowledgeAudienceChanged = errors.New("knowledge source audience changed during refresh admission")

var ErrVCIngestionLimit = errors.New("vc ingestion snapshot exceeds permanent capture limit")

const (
	vcCaptureLimitCandidates = "candidate_budget"
	vcCaptureLimitPosts      = "per_parent_posts"
	vcCaptureLimitText       = "text_bytes"
)

type vcCaptureLimitError struct{ limit string }

func (e vcCaptureLimitError) Error() string { return ErrVCIngestionLimit.Error() }
func (e vcCaptureLimitError) Unwrap() error { return ErrVCIngestionLimit }

func captureLimit(limit string) error { return vcCaptureLimitError{limit: limit} }

func captureLimitKind(err error) string {
	var limit vcCaptureLimitError
	if errors.As(err, &limit) {
		return limit.limit
	}
	return vcCaptureLimitCandidates
}

func logVCCaptureLimit(ctx context.Context, contributor, source uuid.UUID, err error) {
	limit := captureLimitKind(err)
	RequestLogger(ctx).Warn("VC capture limit reached",
		zap.String("reason", "vc_capture_limit"),
		zap.String("limit", limit),
		zap.Stringer("actorID", contributor),
		zap.Stringer("entityId", source),
		logging.ErrorDetails(logging.Diagnostic("vc capture limit: "+limit).Annotate(err)))
}

var guidanceSites = [...]string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}

type VCIngestionRef struct {
	InvocationID uuid.UUID `json:"invocation_id"`
	AgentID      uuid.UUID `json:"agent_id"`
}

type VCIngestionCompletion struct {
	VCIngestionRef
	Version int  `json:"v"`
	Failed  bool `json:"failed"`
}

// VCIngestionJob captures the selection in ai_invocation.proposal.
// It contains no source text or credentials.
type VCIngestionJob struct {
	Requester uuid.UUID  `json:"requester"`
	PersonaID uuid.UUID  `json:"persona_id"`
	Engine    string     `json:"engine"`
	SourceID  *uuid.UUID `json:"source_id,omitempty"`
	Type      string     `json:"type"`
}

func (j VCIngestionJob) matches(p AgentPersona) bool {
	return j.PersonaID == p.ID && j.Engine == p.Engine &&
		((j.Type == "website" && j.SourceID == nil) ||
			(j.SourceID == nil && p.Knowledge == nil) ||
			(j.SourceID != nil && p.Knowledge != nil && *j.SourceID == *p.Knowledge))
}

func ingestionJob(p AgentPersona, sourceType string) (VCIngestionJob, error) {
	typ, err := ingestionType(p, sourceType)
	if err != nil {
		return VCIngestionJob{}, err
	}
	return VCIngestionJob{PersonaID: p.ID, Engine: p.Engine, SourceID: p.EffectiveKnowledge(), Type: typ}, nil
}

func ingestionType(p AgentPersona, sourceType string) (string, error) {
	if p.Kind != "vc" || p.ID == uuid.Nil {
		return "", domain.ErrInvalid
	}
	switch p.Engine {
	case "guidance":
		return "website", nil
	case "expert", "generic", "libra-flow":
		if p.Knowledge != nil && (sourceType == "space" || sourceType == "knowledge_base") {
			return sourceType, nil
		}
		return "", &ValidationError{Code: "KNOWLEDGE_REFRESH_SOURCE_REQUIRED", Message: "Select a space or owned knowledge source before refreshing knowledge.", Cause: domain.ErrInvalid}
	}
	return "", &ValidationError{Code: "KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE", Message: "This contributor engine does not support knowledge refresh.", Cause: domain.ErrInvalid}
}

func (s Creation) refreshContributorKnowledge(ctx context.Context, agent uuid.UUID) error {
	var job VCIngestionJob
	var audienceVersion string
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		var err error
		job, err = prepareKnowledgeRefresh(ctx, tx, agent)
		if err != nil {
			return err
		}
		if job.Type == "space" {
			audienceVersion, err = tx.ReadKnowledgeAudienceVersion(ctx, *job.SourceID)
			return err
		}
		return tx.QueueAgentKnowledge(ctx, agent, job)
	})
	if err != nil || job.Type != "space" {
		return err
	}
	if s.Posts == nil {
		return domain.ErrUnavailable
	}
	return s.admitLinkedKnowledgeRefresh(ctx, agent, job, audienceVersion)
}

func (s Creation) admitLinkedKnowledgeRefresh(ctx context.Context, agent uuid.UUID, job VCIngestionJob, audienceVersion string) error {
	// Release the manager transaction before the authoritative anonymous read:
	// each transaction fixes its identity, and admission needs only one connection.
	public := WithActor(ctx, ActorContext{Anonymous: true})
	for range 2 {
		_, err := s.Posts.Read(public, PostFilter{Parent: job.SourceID, Order: "MANUAL"}, 1, nil, nil, PostReadFields{ParentOnly: true, Selected: []string{}})
		if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
			return &ValidationError{Code: "KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED", Message: "Choose a public space or write knowledge for this contributor.", Cause: domain.ErrInvalid}
		}
		if err != nil {
			return err
		}
		err = s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
			current, err := prepareKnowledgeRefresh(ctx, tx, agent)
			if err != nil {
				return err
			}
			if !current.Equal(job) {
				return domain.ErrConflict
			}
			version, err := tx.LockKnowledgeAudienceVersion(ctx, *job.SourceID)
			if err != nil {
				return err
			}
			// Compare only for change; the version never determines public access.
			// The row lock prevents another audience change until queue commit.
			if version != audienceVersion {
				audienceVersion = version
				return errKnowledgeAudienceChanged
			}
			return tx.QueueAgentKnowledge(ctx, agent, current)
		})
		if !errors.Is(err, errKnowledgeAudienceChanged) {
			return err
		}
	}
	return domain.ErrConflict
}

func prepareKnowledgeRefresh(ctx context.Context, tx CreationTx, agent uuid.UUID) (VCIngestionJob, error) {
	if err := requireDemands(ctx, tx.PostCreation(), agent, "UPDATE"); err != nil {
		return VCIngestionJob{}, err
	}
	p, err := tx.ReadAgentPersona(ctx, agent)
	if err != nil {
		return VCIngestionJob{}, err
	}
	var sourceType string
	if sourceID := p.EffectiveKnowledge(); sourceID != nil {
		if err := contributorKnowledge(ctx, tx, agent, *sourceID); err != nil {
			return VCIngestionJob{}, err
		}
		source, err := tx.Entities().FindByID(ctx, *sourceID)
		if err != nil {
			return VCIngestionJob{}, err
		}
		sourceType = string(source.Type)
	}
	return ingestionJob(p, sourceType)
}

type VCIngestionInput struct {
	KnowledgeRevision string                `json:"knowledgeRevision,omitempty"`
	PersonaID         uuid.UUID             `json:"personaId"`
	Purpose           string                `json:"purpose"`
	Type              string                `json:"type"`
	BaseURLs          []string              `json:"baseUrls,omitempty"`
	KnowledgeID       *uuid.UUID            `json:"bodyOfKnowledgeId,omitempty"`
	Documents         []VCIngestionDocument `json:"documents,omitzero"`
}

type VCIngestionDocument struct {
	ID      uuid.UUID `json:"id"`
	Title   string    `json:"title"`
	Content string    `json:"content"`
	Source  string    `json:"source"`
	Type    string    `json:"type"`
}

type VCIngestionState struct {
	Job   VCIngestionJob
	Actor ActorContext
}

type VCIngestionRepository interface {
	ReadCaptureSpaceKeys(context.Context, []uuid.UUID, int) ([]uuid.UUID, error)
	ReadCapturePosts(context.Context, []uuid.UUID, int, *int) ([]PostPage, error)
	ReadVCIngestion(context.Context, VCIngestionRef) (VCIngestionState, error)
	StartVCIngestion(context.Context, VCIngestionRef, VCIngestionJob) error
	AcceptVCIngestionCompletion(context.Context, VCIngestionCompletion) error
}

type VCIngestions struct {
	Repository VCIngestionRepository
	Reader     *SubtreeService
	Actor      uuid.UUID
}

func (s VCIngestions) systemContext(ctx context.Context) context.Context {
	return WithActor(ctx, ActorContext{Requester: s.Actor, Effective: s.Actor})
}

func (s VCIngestions) Input(ctx context.Context, ref VCIngestionRef) (VCIngestionInput, error) {
	input, err := s.prepareInput(ctx, ref)
	if errors.Is(err, ErrVCIngestionLimit) {
		var source uuid.UUID
		if input.KnowledgeID != nil {
			source = *input.KnowledgeID
		}
		logVCCaptureLimit(ctx, ref.AgentID, source, err)
	}
	if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) || errors.Is(err, ErrVCIngestionLimit) {
		// Workers acknowledge stale inputs without publishing a completion.
		failure := VCIngestionCompletion{VCIngestionRef: ref, Version: 1, Failed: true}
		if finishErr := s.Complete(ctx, failure); finishErr != nil {
			return VCIngestionInput{}, finishErr
		}
	}
	if errors.Is(err, ErrVCIngestionLimit) {
		return VCIngestionInput{}, domain.ErrNotFound
	}
	return input, err
}

func (s VCIngestions) prepareInput(ctx context.Context, ref VCIngestionRef) (VCIngestionInput, error) {
	state, err := s.Repository.ReadVCIngestion(s.systemContext(ctx), ref)
	if err != nil {
		return VCIngestionInput{}, err
	}
	input := VCIngestionInput{PersonaID: state.Job.PersonaID, Purpose: "knowledge", Type: state.Job.Type,
		KnowledgeID: state.Job.SourceID}
	readCtx := WithActor(ctx, state.Actor)
	if state.Job.Type == "space" {
		readCtx = WithActor(ctx, ActorContext{Anonymous: true})
	}
	err = s.Reader.Repository.WithReadScope(readCtx, func(ctx context.Context) error {
		current, err := s.Repository.ReadVCIngestion(ctx, ref)
		if err != nil {
			return err
		}
		if !current.Job.Equal(state.Job) {
			return domain.ErrNotFound
		}
		if input.Type == "website" {
			input.BaseURLs = slices.Clone(guidanceSites[:])
			return nil
		}
		input.Documents, err = s.documents(ctx, *input.KnowledgeID)
		if err == nil && input.Type == "space" {
			input.KnowledgeRevision = snapshotRevision(input.Documents)
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrVCIngestionLimit) {
			return input, err
		}
		return VCIngestionInput{}, err
	}
	err = s.Repository.StartVCIngestion(s.systemContext(ctx), ref, state.Job)
	return input, err
}

func (j VCIngestionJob) Equal(b VCIngestionJob) bool {
	return j.Requester == b.Requester && j.PersonaID == b.PersonaID && j.Engine == b.Engine && j.Type == b.Type &&
		((j.SourceID == nil && b.SourceID == nil) ||
			(j.SourceID != nil && b.SourceID != nil && *j.SourceID == *b.SourceID))
}

func (s VCIngestions) Complete(ctx context.Context, completion VCIngestionCompletion) error {
	if completion.Version != 1 || completion.InvocationID == uuid.Nil || completion.AgentID == uuid.Nil {
		return ErrInvalidVCCompletion
	}
	return s.Repository.AcceptVCIngestionCompletion(s.systemContext(ctx), completion)
}

// ValidVCIngestionJob rechecks persisted commands against the current persona and source.
func ValidVCIngestionJob(j VCIngestionJob, p AgentPersona, sourceType string) bool {
	if !j.matches(p) {
		return false
	}
	typ, err := ingestionType(p, sourceType)
	if err != nil || j.Type != typ {
		return false
	}
	if typ == "website" {
		return j.SourceID == nil
	}
	return true
}
