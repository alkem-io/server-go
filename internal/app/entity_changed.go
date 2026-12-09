package app

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

const EntityChangedKind = "entity.changed.v1"

type EntityChangeRefs struct {
	Subjects []uuid.UUID `json:"subjects"`
	Subtrees []uuid.UUID `json:"subtrees,omitempty"`
}

type changeEnqueuer interface {
	Enqueue(context.Context, []kind.OutboxEvent) error
}

// enqueueCreation enqueues a space creation's facts; search binds space.created.v1 and activity.subspace.created.v1, and
// a creation without either tells search itself.
func enqueueCreation(ctx context.Context, tx changeEnqueuer, id uuid.UUID, events []kind.OutboxEvent) error {
	if len(events) == 0 {
		return EntitySubtreesChanged(ctx, tx, id)
	}
	return tx.Enqueue(ctx, events)
}

// EntityChanged tells the search projection to reconcile id and the other entities whose own rows this intent wrote.
func EntityChanged(ctx context.Context, tx changeEnqueuer, id uuid.UUID, also ...uuid.UUID) error {
	return enqueueEntityChanged(ctx, tx, id, also, nil)
}

// EntitySubtreesChanged keeps a scope change pending until the current descendants are indexed.
func EntitySubtreesChanged(ctx context.Context, tx changeEnqueuer, id uuid.UUID, also ...uuid.UUID) error {
	return enqueueEntityChanged(ctx, tx, id, also, append([]uuid.UUID{id}, also...))
}

func enqueueEntityChanged(ctx context.Context, tx changeEnqueuer, id uuid.UUID, also, subtrees []uuid.UUID) error {
	return tx.Enqueue(ctx, []kind.OutboxEvent{EntityChangedEvent(id, also, subtrees)})
}

func EntityChangedEvent(id uuid.UUID, also, subtrees []uuid.UUID) kind.OutboxEvent {
	refs := EntityChangeRefs{Subjects: []uuid.UUID{id}}
	for _, other := range also {
		if other != uuid.Nil && !slices.Contains(refs.Subjects, other) {
			refs.Subjects = append(refs.Subjects, other)
		}
	}
	for _, root := range subtrees {
		if root != uuid.Nil && !slices.Contains(refs.Subtrees, root) {
			refs.Subtrees = append(refs.Subtrees, root)
		}
	}
	payload, _ := json.Marshal(map[string]any{"entity_id": id, "refs": refs})
	return kind.OutboxEvent{Kind: EntityChangedKind, AggregateID: id, Payload: payload}
}
