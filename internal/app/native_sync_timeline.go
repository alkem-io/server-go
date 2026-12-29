package app

import (
	"bytes"
	"slices"

	"github.com/google/uuid"
)

// Each Matrix list the client sizes names its own page maximum until release: 500 (S23-LIST-PAGE-500; the user, 2026-12-29). A
// larger limit is a full page of 500 and the continuation token, never a refusal.
const (
	syncTimelineLimit     = 500
	threadTimelineLimit   = 500
	relationTimelineLimit = 500
	contextNeighborLimit  = 500
	roomHistoryPageLimit  = 500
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
