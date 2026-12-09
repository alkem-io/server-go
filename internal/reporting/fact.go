package reporting

import (
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const Capability = "reporting"

// Snapshot is the producer's event-time observation. Actor display fields live only in actor_facts.
type Snapshot struct {
	Chain []Node     `json:"chain"`
	Docs  []Document `json:"documents,omitempty"`
	Links []Link     `json:"links,omitempty"`
}

type Node struct {
	ID           uuid.UUID `json:"id"`
	EntityType   string    `json:"entity_type"`
	Handle       string    `json:"handle,omitempty"`
	Name         string    `json:"name,omitempty"`
	PostKind     string    `json:"post_kind,omitempty"`
	State        string    `json:"state,omitempty"`
	DocType      string    `json:"document_type,omitempty"`
	RoomKind     string    `json:"room_kind,omitempty"`
	PollQuestion string    `json:"poll_question,omitempty"`
	FormTitle    string    `json:"form_title,omitempty"`
}

type Document struct {
	ID      uuid.UUID `json:"id"`
	DocType string    `json:"document_type"`
	Handle  string    `json:"handle,omitempty"`
}

type Link struct {
	ID    uuid.UUID `json:"id"`
	Title string    `json:"title,omitempty"`
}

type Actor struct {
	ID         uuid.UUID `json:"-"`
	EntityType string    `json:"actor_type"`
	GuestName  string    `json:"display_name,omitempty"`
	Alkemio    bool      `json:"alkemio,omitempty"`
}

// Observation selects the committed operands that the producer needs to retain.
type Observation struct {
	Subject        uuid.UUID
	Actors         []uuid.UUID
	Document, Link bool
}

func Observe(kind string, payload []byte) (Observation, error) {
	f, eligible, err := decode(app.OutboxMessage{Kind: kind, Payload: payload})
	if err != nil || !eligible {
		return Observation{}, err
	}
	return Observation{Subject: f.subject, Actors: f.actors,
		Document: kind == "post.response.created.v1" && f.Kind == "document",
		Link:     kind == "post.response.created.v1" && f.Kind == "link"}, nil
}

// Freeze preserves other consumers' actor fields and adds no names outside the canonical erasure carrier.
func Freeze(payload []byte, snapshot Snapshot, ids []uuid.UUID, actors map[uuid.UUID]Actor) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	var refs struct{ Actors []uuid.UUID }
	if err := json.Unmarshal(fields["refs"], &refs); err != nil {
		return nil, err
	}
	frozen := map[uuid.UUID]map[string]any{}
	if raw := fields["actor_facts"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &frozen); err != nil {
			return nil, err
		}
	}
	for _, id := range ids {
		actor, found := actors[id]
		if !found || !slices.Contains(refs.Actors, id) {
			continue
		}
		if frozen[id] == nil {
			frozen[id] = map[string]any{}
		}
		frozen[id]["actor_type"], frozen[id]["alkemio"] = actor.EntityType, actor.Alkemio
		if actor.EntityType == "guest" {
			frozen[id]["display_name"] = actor.GuestName
		}
	}
	fields["reporting"], _ = json.Marshal(snapshot)
	if len(frozen) > 0 {
		fields["actor_facts"], _ = json.Marshal(frozen)
	}
	return json.Marshal(fields)
}
