package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const VCInvocationHandler = "ai.invocation"
const VCResultKind = "ai.result.v1"

var ErrInvalidVCCompletion = errors.New("invalid VC completion")

type VCInvocationRef struct {
	InvocationID uuid.UUID `json:"invocation_id"`
	MessageID    uuid.UUID `json:"message_id"`
}

func VCInvocationID(message, agent uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(message, agent[:])
}

type VCCompletion struct {
	VCInvocationRef
	Version     int    `json:"v"`
	Body        string `json:"body,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	Failed      bool   `json:"failed,omitempty"`
}

type VCInvocationInput struct {
	KnowledgeRevision string          `json:"knowledgeRevision,omitempty"`
	LinkedSpace       bool            `json:"-"`
	AgentID           uuid.UUID       `json:"-"`
	Engine            string          `json:"engine"`
	UserID            uuid.UUID       `json:"userID"`
	PersonaID         uuid.UUID       `json:"personaID"`
	Message           string          `json:"message"`
	History           []VCHistoryTurn `json:"history,omitempty"`
	KnowledgeID       *uuid.UUID      `json:"bodyOfKnowledgeID,omitempty"`
	Prompt            []string        `json:"prompt,omitempty"`
	PromptGraph       json.RawMessage `json:"promptGraph,omitempty"`
	External          *VCExternal     `json:"externalConfig,omitempty"`
	ExternalThread    *VCContinuation `json:"externalMetadata,omitempty"`
}

type VCHistoryTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type VCContinuation struct {
	Reference string `json:"threadId"`
}

type VCExternal struct {
	APIKey      string `json:"apiKey,omitempty"`
	Model       string `json:"model,omitempty"`
	AssistantID string `json:"assistantId,omitempty"`
}

type VCMessageFact struct {
	RoomID            uuid.UUID   `json:"room_id"`
	MessageID         uuid.UUID   `json:"message_id"`
	Operation         string      `json:"operation"`
	MentionedActorIDs []uuid.UUID `json:"mentioned_actor_ids"`
	RequestedAt       time.Time   `json:"-"`
}

type VCInvocationRepository interface {
	QueueVCInvocations(context.Context, VCMessageFact) error
	AcceptVCCompletion(context.Context, VCCompletion) error
	ReadVCInvocationInput(context.Context, VCInvocationRef) (VCInvocationInput, error)
	PostVCReply(context.Context, VCCompletion) error
}

type VCInvocations struct {
	Ingestions *VCIngestions
	Posts      *PostService
	Repository VCInvocationRepository
	Actor      uuid.UUID
}

func (s VCInvocations) systemContext(ctx context.Context) context.Context {
	return WithActor(ctx, ActorContext{Requester: s.Actor, Effective: s.Actor})
}

func (s VCInvocations) Handle(ctx context.Context, event OutboxMessage) error {
	ctx = s.systemContext(ctx)
	if event.Kind == VCResultKind {
		var result VCCompletion
		if err := json.Unmarshal(event.Payload, &result); err != nil {
			return err
		}
		return s.Repository.PostVCReply(ctx, result)
	}
	var fact VCMessageFact
	if err := json.Unmarshal(event.Payload, &fact); err != nil {
		return err
	}
	if fact.Operation != "sent" {
		return nil
	}
	fact.RequestedAt = event.CreatedAt
	return s.Repository.QueueVCInvocations(ctx, fact)
}

func (s VCInvocations) Input(ctx context.Context, ref VCInvocationRef) (VCInvocationInput, error) {
	input, err := s.Repository.ReadVCInvocationInput(s.systemContext(ctx), ref)
	if err != nil || !input.LinkedSpace {
		return input, err
	}
	// Recheck public content access before capturing the current eligible snapshot,
	// on retries as well as the first fetch. A space preview is insufficient.
	if s.Posts == nil || s.Ingestions == nil || input.KnowledgeID == nil {
		return VCInvocationInput{}, domain.ErrUnavailable
	}
	public := WithActor(ctx, ActorContext{Anonymous: true})
	_, err = s.Posts.Read(public, PostFilter{Parent: input.KnowledgeID, Order: "MANUAL"}, 1, nil, nil, PostReadFields{ParentOnly: true, Selected: []string{}})
	if err == nil {
		input.KnowledgeRevision, err = s.Ingestions.publicRevision(ctx, *input.KnowledgeID)
		if err == nil {
			return input, nil
		}
	}
	if errors.Is(err, ErrVCIngestionLimit) {
		logVCCaptureLimit(ctx, input.AgentID, *input.KnowledgeID, err)
	}
	if !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, ErrVCIngestionLimit) {
		return VCInvocationInput{}, err
	}
	if err := s.Complete(ctx, VCCompletion{VCInvocationRef: ref, Version: 1, Failed: true}); err != nil {
		return VCInvocationInput{}, err
	}
	return VCInvocationInput{}, domain.ErrNotFound
}

func (s VCInvocations) Complete(ctx context.Context, completion VCCompletion) error {
	if completion.Version != 1 || completion.InvocationID == uuid.Nil || completion.MessageID == uuid.Nil ||
		!completion.Failed && strings.TrimSpace(completion.Body) == "" {
		return ErrInvalidVCCompletion
	}
	return s.Repository.AcceptVCCompletion(s.systemContext(ctx), completion)
}
