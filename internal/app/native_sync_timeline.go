package app

import (
	"bytes"
	"slices"

	"github.com/google/uuid"
)

// Each Matrix list the client sizes names its own page maximum: 500 (alkem-io/server-go#237). A larger limit is a full
// page of 500 and the continuation token, never a refusal. A /context limit is the events around the event, both sides
// together.
const (
	classicSyncTimelineLimit = 500
	slidingSyncTimelineLimit = 500
	threadTimelineLimit      = 500
	relationTimelineLimit    = 500
	contextLimit             = 500
	roomHistoryPageLimit     = 500
)

// SlidingTimelineLimit is the timeline a sliding sync serves a room for the client's timeline_limit.
func SlidingTimelineLimit(limit int) int { return min(limit, slidingSyncTimelineLimit) }

func timelineSenders(events []MessageView) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	for _, event := range events {
		if sender := event.Original.SenderID; sender != nil {
			seen[*sender] = true
		}
	}
	return trueKeys(seen)
}

func memberActors(members map[uuid.UUID]RoomMembership) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	for _, m := range members {
		for _, mem := range m.Members {
			seen[mem.ActorID] = true
		}
	}
	return trueKeys(seen)
}

func trueKeys(set map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(set))
	for id, ok := range set {
		if ok {
			out = append(out, id)
		}
	}
	sortUUIDs(out)
	return out
}

func sortUUIDs(ids []uuid.UUID) {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}
