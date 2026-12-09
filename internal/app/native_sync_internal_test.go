package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rid(n byte) uuid.UUID { return uuid.UUID{15: n} }

func TestWindowSyncListCountsEveryMatchAndCutsRanges(t *testing.T) {
	space, mspace := true, "m.space"
	a, b, c, d := rid(1), rid(2), rid(3), rid(4)
	rooms := []SyncListRoom{
		{ID: c, Activity: 5},
		{ID: a, Activity: 9, Space: space},
		{ID: b, Activity: 5},
		{ID: d, Activity: 1, DM: true},
	}
	orderSyncRooms(rooms)
	require.Equal(t, []uuid.UUID{a, b, c, d}, roomIDs(rooms), "activity desc, room ID tiebreak")

	all := windowSyncList(rooms, SyncListFilters{}, [][2]int{{0, 1}})
	assert.Equal(t, 4, all.Count, "count is the whole eligible match, not the window")
	assert.Equal(t, []uuid.UUID{a, b}, all.Ops[0].Rooms)

	spaces := windowSyncList(rooms, SyncListFilters{RoomTypes: []*string{&mspace}}, [][2]int{{0, 10}})
	assert.Equal(t, 1, spaces.Count)
	assert.Equal(t, []uuid.UUID{a}, spaces.Ops[0].Rooms)

	notDM := false
	plain := windowSyncList(rooms, SyncListFilters{IsDM: &notDM, RoomTypes: []*string{nil}}, [][2]int{{1, 5}})
	assert.Equal(t, 2, plain.Count, "non-space, non-DM")
	assert.Equal(t, []uuid.UUID{c}, plain.Ops[0].Rooms, "range starts at 1, ends at the last match")

	invite := true
	assert.Zero(t, windowSyncList(rooms, SyncListFilters{IsInvite: &invite}, [][2]int{{0, 10}}).Count,
		"no invites: membership is the verdict")
	assert.Equal(t, []uuid.UUID{}, windowSyncList(rooms, SyncListFilters{}, [][2]int{{7, 9}}).Ops[0].Rooms,
		"a range past the end is an empty SYNC, not an error")
}

func roomIDs(rooms []SyncListRoom) []uuid.UUID {
	out := make([]uuid.UUID, len(rooms))
	for i, r := range rooms {
		out[i] = r.ID
	}
	return out
}

func TestWindowSyncListFilters(t *testing.T) {
	mspace := "m.space"
	fav, low, dm, spc := rid(1), rid(2), rid(3), rid(4)
	rooms := []SyncListRoom{
		{ID: fav, Tags: map[string]bool{"m.favourite": true}, Activity: 3},
		{ID: low, Tags: map[string]bool{"m.lowpriority": true}, Activity: 2},
		{ID: dm, DM: true, Activity: 1},
		{ID: spc, Space: true},
	}
	orderSyncRooms(rooms)
	yes, no := true, false
	whole := [][2]int{{0, 9}}
	for _, tc := range []struct {
		f    SyncListFilters
		want []uuid.UUID
	}{
		{SyncListFilters{Tags: []string{"m.favourite"}}, []uuid.UUID{fav}},
		{SyncListFilters{NotTags: []string{"m.lowpriority"}}, []uuid.UUID{fav, dm, spc}},
		{SyncListFilters{NotRoomTypes: []*string{&mspace}}, []uuid.UUID{fav, low, dm}},
		{SyncListFilters{RoomTypes: []*string{nil}}, []uuid.UUID{fav, low, dm}},
		{SyncListFilters{IsDM: &yes}, []uuid.UUID{dm}},
		{SyncListFilters{IsDM: &no, RoomTypes: []*string{&mspace}}, []uuid.UUID{spc}},
		{SyncListFilters{IsInvite: &yes}, nil},
		{SyncListFilters{IsInvite: &no}, []uuid.UUID{fav, low, dm, spc}},
	} {
		w := windowSyncList(rooms, tc.f, whole)
		assert.Equal(t, len(tc.want), w.Count)
		got := w.Ops[0].Rooms
		if len(tc.want) == 0 {
			assert.Empty(t, got)
			continue
		}
		assert.Equal(t, tc.want, got)
	}
}
