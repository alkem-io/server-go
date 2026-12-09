package app

import (
	"bytes"
	"sort"

	"github.com/google/uuid"
)

// SyncListFilters are the MSC4186 list filters the pinned clients send (Element Web's five lists, Element X's
// unfiltered all_rooms). A nil RoomTypes entry stands for "not a space".
type SyncListFilters struct {
	IsDM         *bool
	IsInvite     *bool
	RoomTypes    []*string
	NotRoomTypes []*string
	Tags         []string
	NotTags      []string
}

// SyncListRoom is one eligible room as the list engine orders and filters it.
type SyncListRoom struct {
	ID       uuid.UUID
	Space    bool
	DM       bool
	Tags     map[string]bool
	Activity int64 // ordering only; bump_stamp is a separate presentation value
}

// SyncListWindow is one list's answer: the truthful count over every eligible match and one SYNC op per range.
type SyncListWindow struct {
	Count int
	Ops   []SyncListOp
	IDs   []uuid.UUID // rooms inside the requested ranges, in order
}

type SyncListOp struct {
	Range [2]int
	Rooms []uuid.UUID
}

// orderSyncRooms sorts by activity, newest first, with the room ID as the deterministic tiebreak.
func orderSyncRooms(rooms []SyncListRoom) {
	sort.SliceStable(rooms, func(i, j int) bool {
		if rooms[i].Activity != rooms[j].Activity {
			return rooms[i].Activity > rooms[j].Activity
		}
		return bytes.Compare(rooms[i].ID[:], rooms[j].ID[:]) < 0
	})
}

// windowSyncList filters ordered rooms and cuts the requested ranges. Count covers every match: list windows bound
// the response, never eligible membership (cs-subset-design §3). There are no invites: membership is the verdict.
func windowSyncList(ordered []SyncListRoom, f SyncListFilters, ranges [][2]int) SyncListWindow {
	matched := make([]SyncListRoom, 0, len(ordered))
	for _, r := range ordered {
		if f.matches(r) {
			matched = append(matched, r)
		}
	}
	w := SyncListWindow{Count: len(matched)}
	for _, rg := range ranges {
		op := SyncListOp{Range: rg, Rooms: []uuid.UUID{}}
		for i := max(rg[0], 0); i <= rg[1] && i < len(matched); i++ {
			op.Rooms = append(op.Rooms, matched[i].ID)
			w.IDs = append(w.IDs, matched[i].ID)
		}
		w.Ops = append(w.Ops, op)
	}
	return w
}

func (f SyncListFilters) matches(r SyncListRoom) bool {
	switch {
	case f.IsDM != nil && *f.IsDM != r.DM:
		return false
	case f.IsInvite != nil && *f.IsInvite:
		return false
	case len(f.RoomTypes) > 0 && !roomTypeIn(f.RoomTypes, r.Space):
		return false
	case len(f.NotRoomTypes) > 0 && roomTypeIn(f.NotRoomTypes, r.Space):
		return false
	case len(f.Tags) > 0 && !anyTagIn(r.Tags, f.Tags):
		return false
	case len(f.NotTags) > 0 && anyTagIn(r.Tags, f.NotTags):
		return false
	}
	return true
}

func roomTypeIn(types []*string, space bool) bool {
	for _, t := range types {
		if (t == nil && !space) || (t != nil && *t == "m.space" && space) {
			return true
		}
	}
	return false
}

func anyTagIn(tags map[string]bool, want []string) bool {
	for _, t := range want {
		if tags[t] {
			return true
		}
	}
	return false
}

// SyncListWindows answers all requested Matrix lists over the same ordered eligible set.
func SyncListWindows(rooms []SyncListRoom, lists map[string]SyncListRequest) map[string]SyncListWindow {
	orderSyncRooms(rooms)
	windows := make(map[string]SyncListWindow, len(lists))
	for name, list := range lists {
		windows[name] = windowSyncList(rooms, list.Filters, list.Ranges)
	}
	return windows
}

type SyncListRequest struct {
	Filters SyncListFilters
	Ranges  [][2]int
}
