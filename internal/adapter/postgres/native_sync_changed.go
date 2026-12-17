package postgres

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// readChangedRooms answers a room wake against the request's last page (req.Prior) in this read's own snapshot, so
// every row new since that page is in a room it reads again; another actor's private row is no change. It reports
// false when the wake needs the full read: a membership row, a change under sliding windows, whose lists it may
// reorder, or a position from another cluster. Otherwise the prior page stands with the new position, its changed
// rooms read again in place and its peers' presence read again, since presence wakes come through room keys and
// write no row. Unchanged rooms are not authorized again here: a time-only expiry in one shows as a leave at the next
// full read, the long-poll timeout or the next request, so at most one sync timeout later.
func readChangedRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, page *app.ConversationSyncPage, limit int) (bool, error) {
	prior := req.Prior
	if !page.Next.SameCluster(&prior.Next) {
		return false, nil
	}
	rows, err := bound.q.NativeSyncChangedRooms(ctx, sqlc.NativeSyncChangedRoomsParams{Rooms: prior.Watched, PreviousSnapshot: prior.Next.Snapshot})
	if err != nil {
		return false, fmt.Errorf("read changed rooms: %w", err)
	}
	changed := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		if row.Membership {
			return false, nil
		}
		changed = append(changed, row.RoomID)
	}
	if len(changed) != 0 && req.SelectRooms != nil {
		return false, nil
	}
	next := page.Next
	*page = *prior
	page.Next = next
	if len(changed) != 0 {
		if err := mergeChangedRooms(ctx, bound, req, page, changed, limit); err != nil {
			return true, err
		}
	}
	if page.RoomFacts != nil && req.PresenceWait > 0 {
		peers := make([]uuid.UUID, 0, len(page.RoomFacts.Presence))
		for _, peer := range page.RoomFacts.Presence {
			peers = append(peers, peer.Actor)
		}
		page.RoomFacts.Presence, err = readPeerPresence(ctx, bound, peers, req.PresenceWait)
	}
	return true, err
}

// mergeChangedRooms reads the changed rooms as the full read does and puts them in place of their prior versions. A
// room no longer readable drops out, as it does from a full read.
func mergeChangedRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, page *app.ConversationSyncPage,
	changed []uuid.UUID, limit int,
) error {
	rooms, err := readConversationSyncRooms(ctx, bound, req, changed)
	if err != nil {
		return err
	}
	fresh := app.ConversationSyncPage{Rooms: rooms}
	if err := readClassicRoomData(ctx, bound, req, &fresh, &req.Since.Snapshot, limit); err != nil {
		return err
	}
	page.Rooms = append(slices.DeleteFunc(slices.Clone(page.Rooms), func(room app.ConversationSyncRoom) bool {
		return slices.Contains(changed, room.ID)
	}), fresh.Rooms...)
	if facts, again := page.RoomFacts, fresh.RoomFacts; facts != nil && again != nil {
		for _, id := range changed {
			delete(facts.Members, id)
			delete(facts.WorldReadable, id)
			delete(facts.CallStates, id)
		}
		facts.Members = mergeMap(facts.Members, again.Members)
		facts.WorldReadable = mergeMap(facts.WorldReadable, again.WorldReadable)
		facts.CallStates = mergeMap(facts.CallStates, again.CallStates)
		facts.Profiles = mergeMap(facts.Profiles, again.Profiles)
	}
	return nil
}

func mergeMap[V any](dst, src map[uuid.UUID]V) map[uuid.UUID]V {
	if dst == nil {
		return src
	}
	maps.Copy(dst, src)
	return dst
}
