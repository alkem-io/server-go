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

// SpacesPageSize is temporary until release: 500 spaces for now.
const SpacesPageSize = 500

func orEmptyPA(s []SpacePlanAssignment) []SpacePlanAssignment {
	if s == nil {
		return []SpacePlanAssignment{}
	}
	return s
}
