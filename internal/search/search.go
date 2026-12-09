// Package search reconciles the Elasticsearch index from the current database state.
package search

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
)

const ProjectionCapability = "search"
const ReindexCapability = "search-reindex"

type Deps struct {
	Index         *searchadapter.Index
	Store         store
	Declarations  app.SearchDeclarations
	QueueBackfill func(context.Context) error
}

type store interface {
	SearchEntities(context.Context, []uuid.UUID) ([]postgres.SearchEntity, error)
	SearchDescendants(context.Context, []uuid.UUID, []string) ([]uuid.UUID, error)
	SearchEntityIDsAfter(context.Context, []string, uuid.UUID, int32) ([]uuid.UUID, error)
}

type Service struct {
	deps     Deps
	prepared atomic.Bool
}

func New(deps Deps) *Service { return &Service{deps: deps} }

func Keys(event app.OutboxMessage) ([]app.ReconcileTarget, error) {
	switch event.Kind {
	case "space.created.v1", "activity.subspace.created.v1", "post.published.v1", "post.response.created.v1":
		return []app.ReconcileTarget{{ID: event.AggregateID, Subtree: true}}, nil
	case app.EntityChangedKind:
	default:
		return []app.ReconcileTarget{{ID: event.AggregateID}}, nil
	}
	var payload struct{ Refs app.EntityChangeRefs }
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return nil, err
	}
	targets := make([]app.ReconcileTarget, len(payload.Refs.Subjects))
	positions := make(map[uuid.UUID]int, len(targets))
	for i, id := range payload.Refs.Subjects {
		positions[id] = i
		targets[i].ID = id
	}
	for _, id := range payload.Refs.Subtrees {
		i, present := positions[id]
		if !present {
			return nil, fmt.Errorf("reconcile subtree is missing from subjects")
		}
		targets[i].Subtree = true
	}
	return targets, nil
}

func (s *Service) Reconcile(ctx context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]error, error) {
	if err := s.Prepare(ctx); err != nil {
		return nil, err
	}
	plans, err := s.reconcile(ctx, targets)
	if err != nil {
		return nil, fmt.Errorf("read search projection: %w", err)
	}
	failed := map[uuid.UUID]error{}
	for _, target := range targets {
		id := target.ID
		plan := plans[id]
		err := plan.err
		// Keep the old entry until the sweep succeeds so retries can still identify it.
		if err == nil && plan.sweep {
			if err = s.deps.Index.DeleteByAncestor(ctx, id); err != nil {
				err = fmt.Errorf("sweep search descendants: %w", err)
			}
		}
		if err == nil {
			err = s.writeActions(ctx, plan.actions)
		}
		if err != nil {
			failed[id] = err
		}
	}
	return failed, nil
}

// Prepare ensures the mapping and queues a rebuild of an empty index before an incremental write can fill it.
func (s *Service) Prepare(ctx context.Context) error {
	if s.prepared.Load() {
		return nil
	}
	if err := s.deps.Index.Ensure(ctx); err != nil {
		return fmt.Errorf("ensure search index: %w", err)
	}
	entries, err := s.deps.Index.Count(ctx)
	if err != nil {
		return fmt.Errorf("count search index: %w", err)
	}
	if entries == 0 {
		if err := s.deps.QueueBackfill(ctx); err != nil {
			return fmt.Errorf("enqueue search backfill: %w", err)
		}
	}
	s.prepared.Store(true)
	return nil
}

func (s *Service) writeActions(ctx context.Context, actions []searchadapter.Action) error {
	rejected, err := s.deps.Index.Bulk(ctx, actions)
	if err != nil {
		return fmt.Errorf("write search index: %w", err)
	}
	if len(rejected) != 0 {
		return fmt.Errorf("search index rejected %d bulk items", len(rejected))
	}
	return nil
}
