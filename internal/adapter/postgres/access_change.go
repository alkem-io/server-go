package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type accessScope string

const (
	accessActor   accessScope = "actor"
	accessSubtree accessScope = "subtree"
)

type accessChange struct {
	scope accessScope
	id    uuid.UUID
}

// Access changes share the writer's transaction. A platform change covers every
// other scope recorded during the write.
func (s *BoundStore) writeAccessChanges(ctx context.Context, write func(context.Context, *BoundStore) error) error {
	if s.accessChanges != nil {
		return write(ctx, s)
	}
	changes := make(map[accessChange]struct{})
	s.accessChanges = changes
	if err := write(ctx, s); err != nil {
		return err
	}
	whole := accessChange{accessSubtree, entity.PlatformID}
	if _, found := changes[whole]; found {
		clear(changes)
		changes[whole] = struct{}{}
	}
	events := make([]kind.OutboxEvent, 0, len(changes))
	for change := range changes {
		events = append(events, kind.OutboxEvent{Kind: "access.changed.v1", AggregateID: change.id,
			Payload: []byte(`{"scope":"` + string(change.scope) + `"}`)})
	}
	return (&transaction{s}).Enqueue(ctx, events)
}

func (s *BoundStore) recordAccessChange(scope accessScope, ids ...uuid.UUID) {
	for _, id := range ids {
		s.accessChanges[accessChange{scope, id}] = struct{}{}
	}
}

func (s *BoundStore) recordCredentialLoss(actor uuid.UUID, holderType string) {
	if s.registry.lendingTypes[holderType] {
		s.recordAccessChange(accessSubtree, entity.PlatformID)
	} else {
		s.recordAccessChange(accessActor, actor)
	}
}

// An invitation held by an organization or a virtual contributor lets that account's admins read the invited space while it
// is open (the invitation_account path), so each change of its state names that space's subtree, whatever caused it.
func (s *BoundStore) recordInvitedSpace(space uuid.UUID, accountInvitation bool) {
	if accountInvitation {
		s.recordAccessChange(accessSubtree, space)
	}
}
