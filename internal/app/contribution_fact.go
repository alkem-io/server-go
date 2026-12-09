package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

// ContributionFact carries attribution and a typed subject. Enqueue observes its name and ancestry in the write transaction.
func ContributionFact(ctx context.Context, name string, subject uuid.UUID, origin string) kind.OutboxEvent {
	actor := ActorFrom(ctx)
	actors := []uuid.UUID{actor.Effective}
	attribution := map[string]uuid.UUID{"effective": actor.Effective}
	if actor.Requester != actor.Effective {
		actors = append(actors, actor.Requester)
		attribution["initiator"] = actor.Requester
	}
	fact := struct {
		Subject     uuid.UUID              `json:"subject_id"`
		Origin      string                 `json:"origin,omitempty"`
		OccurredAt  time.Time              `json:"occurred_at"`
		Attribution map[string]uuid.UUID   `json:"attribution"`
		Refs        map[string][]uuid.UUID `json:"refs"`
	}{subject, origin, time.Now().UTC(), attribution, map[string][]uuid.UUID{"actors": actors, "subjects": {subject}}}
	payload, _ := json.Marshal(fact)
	return kind.OutboxEvent{Kind: name, AggregateID: subject, Payload: payload}
}
