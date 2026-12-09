package app

import (
	"bytes"
	"slices"

	"github.com/google/uuid"
)

const (
	maxTimelineWindow = 100
	// Synapse v1.132.0 caps /messages pagination at 1000 (synapse/streams/config.py:36,77-78).
	maxRoomHistoryPage = 1000
)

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
