package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (t *graphCreationTx) QueueAgentKnowledge(ctx context.Context, agent uuid.UUID, job app.VCIngestionJob) error {
	if _, err := t.q.LockVCIngestionAgent(ctx, agent); err != nil {
		return mapErr(err)
	}
	if err := t.q.SupersedeVCIngestions(ctx, agent); err != nil {
		return err
	}
	actor := app.ActorFrom(ctx)
	job.Requester = actor.Requester
	raw, _ := json.Marshal(job)
	ref := app.VCIngestionRef{InvocationID: uuid.New(), AgentID: agent}
	if err := t.q.CreateVCIngestion(ctx, sqlc.CreateVCIngestionParams{ID: ref.InvocationID, Actor: actor.Effective, Agent: agent, Proposal: raw}); err != nil {
		return err
	}
	if _, err := readVCIngestion(ctx, t.BoundStore, ref); err != nil {
		return err
	}
	payload, _ := json.Marshal(ref)
	eventKind := app.VCIngestSpaceKind
	if job.Type == "website" {
		eventKind = app.VCIngestWebsiteKind
	}
	return t.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: agent, Payload: payload}})
}

func readVCIngestion(ctx context.Context, bound *BoundStore, ref app.VCIngestionRef) (app.VCIngestionState, error) {
	row, err := bound.q.ReadVCIngestion(ctx, sqlc.ReadVCIngestionParams{ID: ref.InvocationID, Agent: ref.AgentID})
	if err != nil {
		return app.VCIngestionState{}, mapErr(err)
	}
	return vcIngestionState(row, ref)
}

func vcIngestionState(row sqlc.ReadVCIngestionRow, ref app.VCIngestionRef) (app.VCIngestionState, error) {
	var job app.VCIngestionJob
	if err := json.Unmarshal(row.Proposal, &job); err != nil {
		return app.VCIngestionState{}, err
	}
	persona := app.AgentPersona{ID: row.Persona, Kind: row.Kind, Engine: row.Engine, Knowledge: row.KnowledgeEntityID}
	if row.Status != "pending" && row.Status != "running" ||
		job.Type != "website" && row.SourceType == "knowledge_base" && row.SourceParent != ref.AgentID ||
		!app.ValidVCIngestionJob(job, persona, row.SourceType) {
		return app.VCIngestionState{}, domain.ErrNotFound
	}
	return app.VCIngestionState{Job: job, Actor: app.ActorContext{Requester: job.Requester, Effective: row.OnBehalfOf}}, nil
}

func (s *Store) ReadVCIngestion(ctx context.Context, ref app.VCIngestionRef) (app.VCIngestionState, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.VCIngestionState, error) {
		return readVCIngestion(ctx, bound, ref)
	})
}

func (s *Store) StartVCIngestion(ctx context.Context, ref app.VCIngestionRef, job app.VCIngestionJob) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if _, err := bound.q.LockVCIngestionAgent(ctx, ref.AgentID); err != nil {
			return mapErr(err)
		}
		state, err := readVCIngestion(ctx, bound, ref)
		if err != nil {
			return err
		}
		if !job.Equal(state.Job) {
			return domain.ErrNotFound
		}
		n, err := bound.q.StartVCIngestion(ctx, ref.InvocationID)
		if err == nil && n != 1 {
			return domain.ErrNotFound
		}
		return mapErr(err)
	})
}

func (s *Store) AcceptVCIngestionCompletion(ctx context.Context, result app.VCIngestionCompletion) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if _, err := bound.q.LockVCIngestionAgent(ctx, result.AgentID); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		target, err := bound.q.ReadVCIngestion(ctx, sqlc.ReadVCIngestionParams{ID: result.InvocationID, Agent: result.AgentID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if target.Status != "running" && (!result.Failed || target.Status != "pending") {
			return nil
		}
		state, err := vcIngestionState(target, result.VCIngestionRef)
		if errors.Is(err, domain.ErrNotFound) {
			return bound.q.FinishVCIngestion(ctx, sqlc.FinishVCIngestionParams{ID: result.InvocationID, Status: "failed"})
		}
		if err != nil {
			return err
		}
		status := "done"
		if result.Failed {
			status = "failed"
		}
		if err := bound.q.FinishVCIngestion(ctx, sqlc.FinishVCIngestionParams{ID: result.InvocationID, Status: status}); err != nil {
			return err
		}
		if result.Failed {
			return nil
		}
		return bound.q.MarkVCKnowledgeIngested(ctx, state.Job.PersonaID)
	})
}

func (t *graphCreationTx) ReadKnowledgeAudienceVersion(ctx context.Context, source uuid.UUID) (string, error) {
	version, err := t.q.ReadKnowledgeAudienceVersion(ctx, source)
	return version, mapErr(err)
}

func (t *graphCreationTx) LockKnowledgeAudienceVersion(ctx context.Context, source uuid.UUID) (string, error) {
	version, err := t.q.LockKnowledgeAudienceVersion(ctx, source)
	return version, mapErr(err)
}
