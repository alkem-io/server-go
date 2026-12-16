package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

// This server-authored status is reserved for terminal query failures. Never
// include the question, source, provider response or an external continuation.
const vcFailureNotice = "I couldn't answer this time. Try again. If this continues, ask my manager to check my settings and refresh my knowledge."

type VCInvocationStore struct {
	Store      *Store
	Renderer   app.NativeEventRenderer
	OpenSecret func(uuid.UUID, []byte) ([]byte, error)
}

func (s VCInvocationStore) QueueVCInvocations(ctx context.Context, fact app.VCMessageFact) error {
	return writeOnly(ctx, s.Store, func(ctx context.Context, bound *BoundStore) error {
		candidates, err := bound.q.VCInvocationCandidates(ctx, sqlc.VCInvocationCandidatesParams{
			Room: fact.RoomID, Message: fact.MessageID, Mentions: fact.MentionedActorIDs,
			Engines: slices.Collect(maps.Keys(bound.registry.vcSubjects)),
		})
		if err != nil {
			return err
		}
		params := sqlc.CreateVCInvocationsParams{Room: fact.RoomID, RequestedAt: fact.RequestedAt}
		subjects := make(map[uuid.UUID]string, len(candidates))
		for _, candidate := range candidates {
			subject := s.Store.registry.vcSubjects[candidate.Engine]
			if subject == "" || candidate.Sender == uuid.Nil || strings.TrimSpace(candidate.Body) == "" {
				continue
			}
			id := app.VCInvocationID(fact.MessageID, candidate.Agent)
			params.Ids = append(params.Ids, id)
			params.Agents = append(params.Agents, candidate.Agent)
			params.Accounts = append(params.Accounts, candidate.Account)
			params.Sender = candidate.Sender
			if !candidate.Conversation {
				params.Chain = &candidate.Chain
			}
			subjects[id] = subject
		}
		if len(params.Ids) == 0 {
			return nil
		}
		inserted, err := bound.q.CreateVCInvocations(ctx, params)
		if err != nil {
			return err
		}
		events := make([]kind.OutboxEvent, 0, len(inserted))
		for _, id := range inserted {
			payload, _ := json.Marshal(struct {
				app.VCInvocationRef
				RoomID uuid.UUID `json:"room_id"`
			}{VCInvocationRef: app.VCInvocationRef{InvocationID: id, MessageID: fact.MessageID}, RoomID: fact.RoomID})
			events = append(events, kind.OutboxEvent{Kind: subjects[id], AggregateID: fact.RoomID, Payload: payload})
		}
		tx := transaction{BoundStore: bound}
		return tx.Enqueue(ctx, events)
	})
}

func (s VCInvocationStore) ReadVCInvocationInput(ctx context.Context, ref app.VCInvocationRef) (app.VCInvocationInput, error) {
	return writeValue(ctx, s.Store, func(ctx context.Context, bound *BoundStore) (app.VCInvocationInput, error) {
		row, err := bound.q.StartVCInvocationInput(ctx, sqlc.StartVCInvocationInputParams{
			ID: ref.InvocationID, Message: ref.MessageID, FailureNotice: vcFailureNotice,
		})
		if err != nil {
			return app.VCInvocationInput{}, err
		}
		if app.VCInvocationID(ref.MessageID, row.AgentID) != ref.InvocationID || bound.registry.vcSubjects[row.Engine] == "" {
			return app.VCInvocationInput{}, domain.ErrNotFound
		}
		input, err := s.vcInvocationInput(row)
		if err != nil || input.KnowledgeID == nil {
			return input, err
		}
		knowledge, err := bound.q.GetEntityByID(ctx, *input.KnowledgeID)
		if err != nil {
			return app.VCInvocationInput{}, mapErr(err)
		}
		input.LinkedSpace = knowledge.EntityType == sqlc.AuthzEntityTypeSpace
		return input, nil
	})
}

func (s VCInvocationStore) vcInvocationInput(row sqlc.StartVCInvocationInputRow) (app.VCInvocationInput, error) {
	input := app.VCInvocationInput{Engine: row.Engine, UserID: row.OnBehalfOf, PersonaID: row.Persona, AgentID: row.AgentID,
		Message: row.Body, KnowledgeID: (app.AgentPersona{Engine: row.Engine, Knowledge: row.KnowledgeEntityID}).EffectiveKnowledge()}
	if err := json.Unmarshal(row.History, &input.History); err != nil {
		return input, err
	}
	var config struct {
		Prompt      []string        `json:"prompts"`
		PromptGraph json.RawMessage `json:"prompt_graph"`
		Model       string          `json:"model"`
		External    struct {
			SecretID    *uuid.UUID `json:"secret_id"`
			AssistantID string     `json:"assistant_id"`
		} `json:"external"`
	}
	if err := json.Unmarshal(row.Config, &config); err != nil {
		return input, err
	}
	input.Prompt, input.PromptGraph = config.Prompt, config.PromptGraph
	if row.ExternalRef != "" {
		input.ExternalThread = &app.VCContinuation{Reference: row.ExternalRef}
	}
	if config.Model != "" || config.External.AssistantID != "" || config.External.SecretID != nil {
		input.External = &app.VCExternal{Model: config.Model, AssistantID: config.External.AssistantID}
	}
	if config.External.SecretID != nil {
		if row.SecretID != *config.External.SecretID {
			return input, logging.Diagnostic("VC persona secret missing").Wrap(domain.ErrUnavailable)
		}
		plaintext, err := s.OpenSecret(row.SecretID, row.Ciphertext)
		if err != nil {
			return input, logging.Diagnostic("open VC persona secret").Wrap(err)
		}
		input.External.APIKey = string(plaintext)
		clear(plaintext)
	}
	return input, nil
}

func (s VCInvocationStore) AcceptVCCompletion(ctx context.Context, result app.VCCompletion) error {
	return writeOnly(ctx, s.Store, func(ctx context.Context, bound *BoundStore) error {
		row, err := bound.q.ReadVCCompletionTarget(ctx, result.InvocationID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.Operation != "query" || app.VCInvocationID(result.MessageID, row.AgentID) != result.InvocationID) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.Status != "running" && (!result.Failed || row.Status != "pending") {
			return nil
		}
		transition := sqlc.TransitionVCInvocationParams{ID: result.InvocationID, Agent: row.AgentID, Sender: row.OnBehalfOf,
			Room: row.TargetID, Account: row.AccountID, RequestedAt: row.CreatedAt, CurrentStatus: row.Status}
		status := "done"
		if result.Failed {
			status = "failed"
			result.Body, result.ExternalRef = "", ""
		}
		transition.NextStatus = status
		applied, err := transitionVCInvocation(ctx, bound, transition)
		if err != nil || !applied {
			return err
		}
		payload, _ := json.Marshal(struct {
			app.VCCompletion
			Refs map[string][]uuid.UUID `json:"refs"`
		}{VCCompletion: result, Refs: map[string][]uuid.UUID{
			"actors": {row.AgentID, row.OnBehalfOf}, "subjects": {row.TargetID},
		}})
		tx := transaction{BoundStore: bound}
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: app.VCResultKind, AggregateID: row.TargetID, Payload: payload}})
	})
}

func transitionVCInvocation(ctx context.Context, bound *BoundStore, transition sqlc.TransitionVCInvocationParams) (bool, error) {
	applied, err := bound.q.TransitionVCInvocation(ctx, transition)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err == nil && !applied {
		// The known invocation disappeared before the write. Roll back the attempted insert.
		return false, domain.ErrConflict
	}
	return applied, err
}

func (s VCInvocationStore) PostVCReply(ctx context.Context, result app.VCCompletion) error {
	if result.Failed {
		result.Body, result.ExternalRef = vcFailureNotice, ""
	}
	row, err := readValue(ctx, s.Store, func(ctx context.Context, bound *BoundStore) (sqlc.ReadVCReplyTargetRow, error) {
		row, err := bound.q.ReadVCReplyTarget(ctx, sqlc.ReadVCReplyTargetParams{
			ID: result.InvocationID, Message: result.MessageID, Failed: result.Failed,
		})
		if err == nil && (app.VCInvocationID(result.MessageID, row.AgentID) != result.InvocationID || bound.registry.vcSubjects[row.Engine] == "") {
			return row, domain.ErrNotFound
		}
		return row, mapErr(err)
	})
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	system := app.ActorFrom(ctx).Effective
	ctx = app.WithActor(ctx, app.ActorContext{Requester: row.AgentID, Effective: row.AgentID})
	ctx = app.WithMessageIdentity(ctx, app.MessageIdentity{Transport: app.MessageTransportServer, ServiceActorID: system})
	return writeOnly(ctx, s.Store, func(ctx context.Context, bound *BoundStore) error {
		writer := nativeMessageWriter{store: bound.Store, renderer: s.Renderer, failureNotice: result.Failed}
		input := app.SendMessageInput{RoomID: row.TargetID, Body: result.Body, ReplyTo: &result.MessageID,
			TransactionID: result.InvocationID.String(), VCInvocation: &result.InvocationID}
		if !row.Conversation {
			input.ThreadRoot = &row.Chain
		}
		_, err := writer.WriteNativeMessage(ctx, app.NativeMessageCommand{Send: &input})
		if errors.Is(err, domain.ErrForbidden) || errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || result.ExternalRef == "" {
			return err
		}
		return bound.q.ContinueVCBinding(ctx, sqlc.ContinueVCBindingParams{Room: row.TargetID, Agent: row.AgentID,
			RequestedAt: row.CreatedAt, Chain: input.ThreadRoot, ExternalRef: result.ExternalRef})
	})
}
