package matrixclient

import (
	"net/url"
	"strconv"
)

// defaultMessagesLimit is the CS API's /messages default.
const defaultMessagesLimit = 10

// historyPaging is the direction and page size a history route pages with: backwards by default, the CS API's
// default limit when none is given.
func historyPaging(q url.Values) (forward bool, limit int, err error) {
	switch q.Get("dir") {
	case "", "b":
	case "f":
		forward = true
	default:
		return false, 0, InvalidParam("dir")
	}
	limit = defaultMessagesLimit
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 0 {
			return false, 0, InvalidParam("limit")
		}
	}
	return forward, limit, nil
}
