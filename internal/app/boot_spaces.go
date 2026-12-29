package app

import (
	"github.com/google/uuid"
)

type SpaceCursor struct {
	Activity int64
	Order    int32
	ID       uuid.UUID
}
type SpacePageRow struct {
	ID     uuid.UUID
	Cursor SpaceCursor
}
type SpacePage struct {
	Total       *int
	Rows        []SpacePageRow
	Headers     map[uuid.UUID]*NodeHeader
	HasNext     bool
	HasPrevious bool
}

// Each spaces list names its own page maximum until release: 500 per request (S23-LIST-PAGE-500; the user, 2026-12-29). A
// request above it is a full page of the maximum with a next page and a cursor where the list has one, never a refusal.
const (
	SpacesListLimit   = 500 // Query.spaces
	SubtreeListLimit  = 500 // Query.subtree
	WalkListLimit     = 500 // Query.walk
	RecentSpacesLimit = 500 // Viewer.recentSpaces
	SubspacesLimit    = 500 // Space.subspaces
)

func orEmptyPA(s []SpacePlanAssignment) []SpacePlanAssignment {
	if s == nil {
		return []SpacePlanAssignment{}
	}
	return s
}
