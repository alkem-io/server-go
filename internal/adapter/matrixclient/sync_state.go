package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// ComputedStates is M6's serialization of computed room state (m.room.create, name/avatar/topic, collapsed edges,
// room context): the one computed-state renderer, shared by sync and hierarchy. A room absent from RoomStates has
// no current state for the actor. Cleared is the explicit "no longer set" content of a computed type (R3/R4).
type ComputedStates interface {
	RoomStates(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error)
	Cleared(eventType string) json.RawMessage
}

// SyncStates implements app.SyncStateRenderer for Matrix: M6's computed state plus the room's access presentation,
// M5's current powers and its selected members.
type SyncStates struct {
	IDs      MatrixIDs
	Computed ComputedStates
	Calls    func(context.Context, []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error)
}

// roomPolicy is the room's access presentation (cs-subset-design §2): invite-only joins, no guests, and history
// world_readable exactly when the anonymous READ verdict holds, otherwise shared (history READ under the current
// verdict) — never a fixed constant, and the same for every viewer.
func roomPolicy(worldReadable bool) []app.SyncStateEvent {
	history := json.RawMessage(`{"history_visibility":"shared"}`)
	if worldReadable {
		history = json.RawMessage(`{"history_visibility":"world_readable"}`)
	}
	return []app.SyncStateEvent{
		{Type: "m.room.join_rules", Content: json.RawMessage(`{"join_rule":"invite"}`)},
		{Type: "m.room.history_visibility", Content: history},
		{Type: "m.room.guest_access", Content: json.RawMessage(`{"guest_access":"forbidden"}`)},
	}
}

func (s SyncStates) RoomStates(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID, facts app.SyncRoomFacts) (map[uuid.UUID][]app.SyncStateEvent, error) {
	out, err := s.Computed.RoomStates(ctx, actor, rooms)
	if err != nil {
		return nil, err
	}
	if s.Calls != nil {
		facts.CallStates, err = s.Calls(ctx, rooms)
		if err != nil {
			return nil, err
		}
	}
	for room, computed := range out {
		m, ok := facts.Members[room]
		if !ok {
			delete(out, room) // no current membership verdict: no state
			continue
		}
		events, err := s.roomEvents(room, computed, m, &facts)
		if err != nil {
			return nil, err
		}
		out[room] = events
	}
	return out, nil
}

func (s SyncStates) Cleared(eventType string) json.RawMessage { return s.Computed.Cleared(eventType) }

func (s SyncStates) roomEvents(room uuid.UUID, computed []app.SyncStateEvent, m app.RoomMembership, facts *app.SyncRoomFacts) ([]app.SyncStateEvent, error) {
	if facts.CallStates != nil && !m.IsSpace {
		m.PowerLevels.Events[app.MatrixCallMember] = 0
	}
	membership, err := s.MembershipState(m, facts.Profiles)
	if err != nil {
		return nil, err
	}
	computed = append(computed, facts.CallStates[room]...)
	computed = append(computed, roomPolicy(facts.WorldReadable[room])...)
	return append(computed, membership...), nil
}

// MembershipState serializes M5's current power exceptions and selected members. The server sends computed state.
func (s SyncStates) MembershipState(m app.RoomMembership, profiles map[uuid.UUID]app.SyncProfile) ([]app.SyncStateEvent, error) {
	members, err := memberEvents(s.IDs, m, profiles)
	if err != nil {
		return nil, err
	}
	return append([]app.SyncStateEvent{s.IDs.powerLevelEvent(m.PowerLevels)}, members...), nil
}

type powerLevelContent struct {
	Ban           int            `json:"ban"`
	Events        map[string]int `json:"events"`
	EventsDefault int            `json:"events_default"`
	Invite        int            `json:"invite"`
	Kick          int            `json:"kick"`
	Notifications map[string]int `json:"notifications"`
	Redact        int            `json:"redact"`
	StateDefault  int            `json:"state_default"`
	Users         map[string]int `json:"users"`
	UsersDefault  int            `json:"users_default"`
}

func (m MatrixIDs) powerLevelEvent(p app.RoomPowerLevels) app.SyncStateEvent {
	users := map[string]int{m.User(m.System): 100}
	for id, level := range p.Users {
		users[m.User(id)] = level
	}
	content, _ := json.Marshal(powerLevelContent{
		Ban: p.Ban, Events: p.Events, EventsDefault: p.EventsDefault, Invite: p.Invite,
		Kick: p.Kick, Notifications: map[string]int{"room": p.NotifyRoom}, Redact: p.Redact,
		StateDefault: p.StateDefault, Users: users, UsersDefault: p.UsersDefault,
	}) // Only integer values and maps of integers.
	return app.SyncStateEvent{Type: "m.room.power_levels", Content: content}
}

// memberEvents serializes M5's selected members with the face the viewer may see; a leave carries none. The avatar is
// the selected avatar's locator through the one media codec, never its file; without a locator it is omitted.
func memberEvents(ids MatrixIDs, m app.RoomMembership, profiles map[uuid.UUID]app.SyncProfile) ([]app.SyncStateEvent, error) {
	out := make([]app.SyncStateEvent, 0, len(m.Members))
	for _, mem := range m.Members {
		prof := profiles[mem.ActorID]
		content := map[string]any{"membership": mem.Membership}
		if mem.Membership == "join" {
			faceContent(ids, prof, content)
		}
		raw, err := json.Marshal(content)
		if err != nil {
			return nil, fmt.Errorf("encode member state: %w", err)
		}
		out = append(out, app.SyncStateEvent{Type: "m.room.member", StateKey: ids.User(mem.ActorID), Ref: mem.ActorID, Content: raw})
	}
	return out, nil
}

// faceContent writes an actor face as Matrix profile fields.
func faceContent(ids MatrixIDs, face app.SyncProfile, content map[string]any) {
	if face.DisplayName != "" {
		content["displayname"] = face.DisplayName
	}
	if face.AvatarLocatorID != nil {
		content["avatar_url"] = ids.Media(*face.AvatarLocatorID)
	}
}
