package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// computedSource is M6's one computed-state renderer (app.NativeComputedStateService).
type computedSource interface {
	RoomComputedState(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID]app.RoomComputedState, error)
}

// ComputedStateEvents implements ComputedStates: the Matrix serialization of M6's computed room state (projection
// contract §3) — create, name, avatar, topic, room context and the collapsed edges, both endpoints naming only the
// configured server in via. Sync and the hierarchy endpoint share it.
type ComputedStateEvents struct {
	IDs    MatrixIDs
	Source computedSource
}

func (c ComputedStateEvents) RoomStates(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error) {
	states, err := c.Source.RoomComputedState(ctx, actor, rooms)
	if err != nil {
		return nil, fmt.Errorf("computed state: %w", err)
	}
	out := make(map[uuid.UUID][]app.SyncStateEvent, len(states))
	for room, st := range states {
		out[room] = c.stateEvents(st)
	}
	return out, nil
}

func (c ComputedStateEvents) stateEvents(st app.RoomComputedState) []app.SyncStateEvent {
	events := c.events(st)
	out := make([]app.SyncStateEvent, len(events))
	for i, event := range events {
		event.Content, _ = json.Marshal(event.content)
		out[i] = event.SyncStateEvent
	}
	return out
}

func (c ComputedStateEvents) events(st app.RoomComputedState) []computedEvent {
	out := []computedEvent{computed("m.room.create", "", uuid.Nil, roomCreationContent(st.IsSpace))}
	if st.Name != "" {
		out = append(out, computed("m.room.name", "", uuid.Nil, map[string]any{"name": st.Name}))
	}
	if st.AvatarLocatorID != nil {
		out = append(out, computed("m.room.avatar", "", uuid.Nil, map[string]any{"url": c.IDs.Media(*st.AvatarLocatorID)}))
	}
	if st.Topic != "" {
		out = append(out, computed("m.room.topic", "", uuid.Nil, map[string]any{"topic": st.Topic}))
	}
	if st.OwningSpaceID != nil {
		out = append(out, computed("io.alkemio.room_context", "", uuid.Nil, map[string]any{"owning_space_id": c.IDs.Room(*st.OwningSpaceID)}))
	}
	via := []string{c.IDs.Server}
	if p := st.ParentID; p != nil {
		out = append(out, computed("m.space.parent", c.IDs.Room(*p), *p, map[string]any{"via": via, "canonical": true}))
	}
	for _, child := range st.Children {
		out = append(out, computed("m.space.child", c.IDs.Room(child), child, spaceChildContent(c.IDs.Server)))
	}
	return out
}

func spaceChildContent(server string) map[string]any {
	return map[string]any{"via": []string{server}}
}

func roomCreationContent(isSpace bool) map[string]any {
	content := map[string]any{"room_version": nativeRoomVersion, "m.federate": false}
	if isSpace {
		content["type"] = "m.space"
	}
	return content
}

// Cleared is the explicit "no longer set" content of a computed key (R3/R4): an emptied name or topic, otherwise
// empty content, which removes an edge, an avatar or the room context.
func (c ComputedStateEvents) Cleared(eventType string) json.RawMessage {
	switch eventType {
	case "m.room.name":
		return json.RawMessage(`{"name":""}`)
	case "m.room.topic":
		return json.RawMessage(`{"topic":""}`)
	}
	return json.RawMessage(`{}`)
}

type computedEvent struct {
	app.SyncStateEvent
	content map[string]any
}

func computed(eventType, stateKey string, ref uuid.UUID, content map[string]any) computedEvent {
	return computedEvent{SyncStateEvent: app.SyncStateEvent{Type: eventType, StateKey: stateKey, Ref: ref}, content: content}
}

var _ computedSource = (*app.NativeComputedStateService)(nil)
